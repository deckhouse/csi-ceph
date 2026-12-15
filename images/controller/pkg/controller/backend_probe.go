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

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"syscall"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/cephconn"
	"github.com/deckhouse/sds-common-lib/conditions"
)

const (
	probeTimeout       = 40 * time.Second
	probeLoginRetryGap = time.Second
)

type MonitorProbe interface {
	Probe(ctx context.Context, creds cephconn.Credentials) (string, error)
}

type BackendProber struct {
	Probe   MonitorProbe
	Limiter conditions.ProbeLimiter
	Now     func() time.Time

	mu       sync.Mutex
	verdicts map[types.UID]backendVerdict
}

type backendVerdict struct {
	generation int64
	fsid       string
	err        error
}

type backendStatus struct {
	probed bool
	fsid   string
	err    error
	wait   time.Duration
}

func NewBackendProber(conns *cephconn.Conns) *BackendProber {
	return &BackendProber{Probe: cephconn.MonitorProbe{Conns: conns}}
}

func (p *BackendProber) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func connectionCredentials(conn *v1alpha1.CephClusterConnection) cephconn.Credentials {
	return cephconn.Credentials{
		Name:     conn.Name,
		Monitors: conn.Spec.Monitors,
		UserID:   conn.Spec.UserID,
		UserKey:  conn.Spec.UserKey,
	}
}

func (p *BackendProber) check(ctx context.Context, conn *v1alpha1.CephClusterConnection) backendStatus {
	key := string(conn.UID)
	var loginWait time.Duration
	if due, _ := p.Limiter.Due(key, conn.Generation); due {
		probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		fsid, err := p.Probe.Probe(probeCtx, connectionCredentials(conn))
		cancel()
		if ctx.Err() != nil {
			return backendStatus{}
		}
		var limited *cephconn.LoginLimitedError
		switch {
		case errors.As(err, &limited) && limited.LastErr == nil:
			loginWait = max(limited.NextLogin.Sub(p.now()), 0) + probeLoginRetryGap
		case errors.As(err, &limited):
			p.observe(conn, "", limited.LastErr)
		default:
			p.observe(conn, fsid, err)
		}
	}

	_, wait := p.Limiter.Due(key, conn.Generation)
	if loginWait > 0 {
		wait = loginWait
	}
	p.mu.Lock()
	v, ok := p.verdicts[conn.UID]
	p.mu.Unlock()
	if !ok || v.generation != conn.Generation {
		return backendStatus{wait: wait}
	}
	return backendStatus{probed: true, fsid: v.fsid, err: v.err, wait: wait}
}

func (p *BackendProber) observe(conn *v1alpha1.CephClusterConnection, fsid string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if v, ok := p.verdicts[conn.UID]; ok && v.generation > conn.Generation {
		return
	}
	if p.verdicts == nil {
		p.verdicts = map[types.UID]backendVerdict{}
	}
	p.verdicts[conn.UID] = backendVerdict{generation: conn.Generation, fsid: fsid, err: classifyBackendError(err)}
	p.Limiter.Done(string(conn.UID), conn.Generation)
}

func (p *BackendProber) Forget(uid types.UID) {
	p.mu.Lock()
	delete(p.verdicts, uid)
	p.mu.Unlock()
	p.Limiter.Forget(string(uid))
}

func classifyBackendError(err error) error {
	if err == nil {
		return nil
	}
	var code interface{ ErrorCode() int }
	if errors.As(err, &code) {
		switch syscall.Errno(-code.ErrorCode()) {
		case syscall.EPERM, syscall.EACCES:
			return conditions.BackendAuthenticationFailed(err)
		}
	}
	return conditions.BackendUnreachable(err)
}

func recordBackendStage(conds *[]metav1.Condition, generation int64, backend backendStatus, conn *v1alpha1.CephClusterConnection) {
	if !backend.probed {
		conditions.Set(conds, metav1.Condition{
			Type:               conditions.TypeBackendReady,
			Status:             metav1.ConditionUnknown,
			Reason:             conditions.ReasonPending,
			Message:            fmt.Sprintf("the monitors are probed with the current spec within %s", backend.wait.Round(time.Second)),
			ObservedGeneration: generation,
		})
		return
	}

	message := fmt.Sprintf("the monitors %s accepted the key of client.%s and report the cluster FSID %s", strings.Join(conn.Spec.Monitors, ","), conn.Spec.UserID, backend.fsid)
	conditions.ConnectionStages().RecordProbe(conds, generation, conditions.TypeBackendReady, backend.err, message, conn.Spec.UserKey)
}
