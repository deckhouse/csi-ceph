/*
Copyright 2026 Flant JSC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package rbdcapacity

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/cephconn"
	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/logger"
)

// OSDTimeoutError is a request to an OSD that got no answer in time. The
// monitors had answered on the same connection right before it.
type OSDTimeoutError struct {
	Pool string
	Err  error
}

func (e *OSDTimeoutError) Error() string { return e.Err.Error() }
func (e *OSDTimeoutError) Unwrap() error { return e.Err }

func osdError(pool string, err error) error {
	if cephconn.IsTimeout(err) {
		return &OSDTimeoutError{Pool: pool, Err: err}
	}
	return err
}

func osdTimeouts(err error) map[string]error {
	found := map[string]error{}
	var walk func(error)
	walk = func(err error) {
		if err == nil {
			return
		}
		if timeout, ok := err.(*OSDTimeoutError); ok { //nolint:errorlint // every branch of a joined error is walked here
			found[timeout.Pool] = timeout.Err
			return
		}
		switch e := err.(type) { //nolint:errorlint // same
		case interface{ Unwrap() []error }:
			for _, inner := range e.Unwrap() {
				walk(inner)
			}
		case interface{ Unwrap() error }:
			walk(e.Unwrap())
		}
	}
	walk(err)
	return found
}

// poolReads collects what a read has found so far. A read that runs out of time
// goes on in the background, and what it had found by then still counts.
type poolReads struct {
	mu    sync.Mutex
	stats map[string]*PoolStats
	errs  []error
}

func (r *poolReads) add(pool string, stats *PoolStats) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stats == nil {
		r.stats = map[string]*PoolStats{}
	}
	r.stats[pool] = stats
}

func (r *poolReads) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs = append(r.errs, err)
}

func (r *poolReads) err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return errors.Join(r.errs...)
}

func (r *poolReads) result(ctx context.Context, err error) (map[string]*PoolStats, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil && ctx.Err() != nil {
		err = errors.Join(append(append([]error{}, r.errs...), ctx.Err())...)
	}
	return maps.Clone(r.stats), err
}

type osdVerdict struct {
	status  metav1.ConditionStatus
	reason  string
	message string
}

func (v osdVerdict) condition(generation int64) metav1.Condition {
	return metav1.Condition{
		Type:               v1alpha1.ConditionTypeOSDsReachable,
		Status:             v.status,
		Reason:             v.reason,
		Message:            conditions.TruncateMessage(v.message),
		ObservedGeneration: generation,
	}
}

// osdVerdicts says for every pool whether an OSD answered during the read. It
// returns nil if the read did not take place and so says nothing new.
func osdVerdicts(pools []string, stats map[string]*PoolStats, err error, secrets ...string) map[string]osdVerdict {
	var limited *cephconn.LoginLimitedError
	if errors.As(err, &limited) {
		if limited.LastErr == nil {
			return nil
		}
		// Without the time of the next login, which changes on every pass.
		err = limited.LastErr
	}

	timeouts := osdTimeouts(err)
	verdicts := make(map[string]osdVerdict, len(pools))
	for _, pool := range pools {
		s, read := stats[pool]
		timeout, timedOut := timeouts[pool]
		switch {
		case timedOut:
			verdicts[pool] = osdVerdict{metav1.ConditionFalse, conditions.ReasonUnreachable, fmt.Sprintf(
				"no answer to the controller from an OSD of the pool %q: %s; volumes cannot be created if the OSDs do not answer the CSI drivers either; the access from the nodes is not checked",
				pool, conditions.RedactSecrets(timeout.Error(), secrets...))}
		case read && s != nil:
			verdicts[pool] = osdVerdict{metav1.ConditionTrue, v1alpha1.ReasonOSDAnswered, fmt.Sprintf(
				"an OSD of the pool %q answered the controller; the access from the nodes is not checked", pool)}
		case read:
			verdicts[pool] = osdVerdict{metav1.ConditionUnknown, v1alpha1.ReasonOSDCheckFailed, fmt.Sprintf(
				"the pool %q does not exist", pool)}
		case err != nil:
			verdicts[pool] = osdVerdict{metav1.ConditionUnknown, v1alpha1.ReasonOSDCheckFailed, fmt.Sprintf(
				"the OSDs of the pool %q were not checked: %s", pool, conditions.RedactSecrets(err.Error(), secrets...))}
		default:
			verdicts[pool] = osdVerdict{metav1.ConditionUnknown, v1alpha1.ReasonOSDCheckFailed, fmt.Sprintf(
				"the OSDs of the pool %q were not checked", pool)}
		}
	}
	return verdicts
}

// worstVerdict sums the pools up: False if any of them is False, True only if
// all of them are.
func worstVerdict(pools []string, verdicts map[string]osdVerdict) osdVerdict {
	for _, status := range []metav1.ConditionStatus{metav1.ConditionFalse, metav1.ConditionUnknown, metav1.ConditionTrue} {
		var worst osdVerdict
		var messages []string
		for _, pool := range pools {
			if v := verdicts[pool]; v.status == status {
				worst = v
				messages = append(messages, v.message)
			}
		}
		if len(messages) > 0 {
			worst.message = strings.Join(messages, "; ")
			return worst
		}
	}
	return osdVerdict{metav1.ConditionUnknown, v1alpha1.ReasonOSDCheckFailed, "no pool was checked"}
}

func (p *Publisher) recordOSDs(name string, verdicts map[string]osdVerdict) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.osds == nil {
		p.osds = map[poolKey]bool{}
	}
	maps.DeleteFunc(p.osds, func(key poolKey, _ bool) bool { return key.connection == name })
	for pool, v := range verdicts {
		if v.status != metav1.ConditionUnknown {
			p.osds[poolKey{connection: name, pool: pool}] = v.status == metav1.ConditionTrue
		}
	}
}

func (p *Publisher) osdsReachable() map[poolKey]bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.osds)
}

func (p *Publisher) publishOSDs(ctx context.Context, name string, connection *v1alpha1.CephClusterConnection, classes []*v1alpha1.CephStorageClass, pools []string, verdicts map[string]osdVerdict) {
	if verdicts == nil {
		return
	}
	p.recordOSDs(name, verdicts)

	for _, class := range classes {
		cond := verdicts[class.Spec.RBD.Pool].condition(class.Generation)
		err := conditions.UpdateStatus(ctx, p.Client, class, func(sc *v1alpha1.CephStorageClass) {
			if sc.Status == nil {
				sc.Status = &v1alpha1.CephStorageClassStatus{}
			}
			conditions.Set(&sc.Status.Conditions, cond)
		})
		if err != nil && !apierrors.IsNotFound(err) {
			p.Log.Error("unable to publish the OSDsReachable condition of the CephStorageClass", logger.Err(err), "cephStorageClass", class.Name)
		}
	}

	if connection == nil {
		return
	}
	cond := worstVerdict(pools, verdicts).condition(connection.Generation)
	err := conditions.UpdateStatus(ctx, p.Client, connection, func(cc *v1alpha1.CephClusterConnection) {
		if cc.Status == nil {
			cc.Status = &v1alpha1.CephClusterConnectionStatus{}
		}
		conditions.Set(&cc.Status.Conditions, cond)
	})
	if err != nil && !apierrors.IsNotFound(err) {
		p.Log.Error("unable to publish the OSDsReachable condition of the CephClusterConnection", logger.Err(err), "cephClusterConnection", name)
	}
}

// dropUncheckedConnections removes the condition from the connections that have
// no RBD class any more: nothing reads their pools, so it would never change.
func (p *Publisher) dropUncheckedConnections(ctx context.Context, byConnection map[string][]*v1alpha1.CephStorageClass) {
	connections := &v1alpha1.CephClusterConnectionList{}
	if err := p.Client.List(ctx, connections); err != nil {
		p.Log.Error("unable to list the CephClusterConnections", logger.Err(err))
		return
	}
	for i := range connections.Items {
		connection := &connections.Items[i]
		if _, checked := byConnection[connection.Name]; checked || connection.Status == nil ||
			conditions.Get(connection.Status.Conditions, v1alpha1.ConditionTypeOSDsReachable) == nil {
			continue
		}
		err := conditions.UpdateStatus(ctx, p.Client, connection, func(cc *v1alpha1.CephClusterConnection) {
			if cc.Status != nil {
				conditions.Remove(&cc.Status.Conditions, v1alpha1.ConditionTypeOSDsReachable)
			}
		})
		if err != nil && !apierrors.IsNotFound(err) {
			p.Log.Error("unable to remove the OSDsReachable condition of the CephClusterConnection", logger.Err(err), "cephClusterConnection", connection.Name)
		}
	}
}
