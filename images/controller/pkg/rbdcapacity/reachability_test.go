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
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/cephconn"
	"github.com/deckhouse/sds-common-lib/conditions"
)

type cephCode int

func (e cephCode) Error() string  { return fmt.Sprintf("rbd: ret=%d", int(e)) }
func (e cephCode) ErrorCode() int { return int(e) }

func silentOSD(pool string) error {
	return fmt.Errorf("%s: %w", pool, osdError(pool, fmt.Errorf("unable to list the RBD trash: %w", cephCode(-110))))
}

func osdsOfClass(t *testing.T, p *Publisher, name string) *metav1.Condition {
	t.Helper()
	class := &v1alpha1.CephStorageClass{}
	if err := p.Client.Get(context.Background(), client.ObjectKey{Name: name}, class); err != nil {
		t.Fatal(err)
	}
	if class.Status == nil {
		return nil
	}
	return conditions.Get(class.Status.Conditions, v1alpha1.ConditionTypeOSDsReachable)
}

func osdsOfConnection(t *testing.T, p *Publisher) *metav1.Condition {
	t.Helper()
	conn := &v1alpha1.CephClusterConnection{}
	if err := p.Client.Get(context.Background(), client.ObjectKey{Name: "ceph"}, conn); err != nil {
		t.Fatal(err)
	}
	if conn.Status == nil {
		return nil
	}
	return conditions.Get(conn.Status.Conditions, v1alpha1.ConditionTypeOSDsReachable)
}

func wantOSDs(t *testing.T, got *metav1.Condition, status metav1.ConditionStatus, reason string, parts ...string) {
	t.Helper()
	if got == nil {
		t.Fatal("OSDsReachable is absent")
	}
	if got.Status != status || got.Reason != reason {
		t.Errorf("OSDsReachable is %s/%s (%s), want %s/%s", got.Status, got.Reason, got.Message, status, reason)
	}
	for _, part := range parts {
		if !strings.Contains(got.Message, part) {
			t.Errorf("the message %q does not have %q", got.Message, part)
		}
	}
}

func TestSilentOSDMarksOnlyTheClassesOfItsPool(t *testing.T) {
	reader := &fakeReader{
		stats: map[string]map[string]*PoolStats{"user-ceph": {"rbd": {Stored: gi, MaxAvail: 9 * gi}}},
		err:   errors.Join(silentOSD("fast")),
	}
	p := newPublisher(t, reader, connection("ceph"), rbdClass("rbd", "ceph", "rbd"), rbdClass("fast", "ceph", "fast"), cephFSClass("fs", "ceph"))

	syncAt(t, p, time.Now())

	wantOSDs(t, osdsOfClass(t, p, "rbd"), metav1.ConditionTrue, v1alpha1.ReasonOSDAnswered)
	wantOSDs(t, osdsOfClass(t, p, "fast"), metav1.ConditionFalse, conditions.ReasonUnreachable, `"fast"`, "-110")
	wantOSDs(t, osdsOfConnection(t, p), metav1.ConditionFalse, conditions.ReasonUnreachable, `"fast"`)
	if got := osdsOfClass(t, p, "fs"); got != nil {
		t.Errorf("a CephFS class got the condition: %v", got)
	}
	want := map[poolKey]bool{{"ceph", "rbd"}: true, {"ceph", "fast"}: false}
	if diff := cmp.Diff(want, p.osdsReachable(), cmp.AllowUnexported(poolKey{})); diff != "" {
		t.Errorf("metric (-want +got):\n%s", diff)
	}

	reader.stats["user-ceph"]["fast"] = &PoolStats{Stored: gi, MaxAvail: gi}
	reader.err = nil
	syncAt(t, p, time.Now().Add(time.Minute))

	wantOSDs(t, osdsOfClass(t, p, "fast"), metav1.ConditionTrue, v1alpha1.ReasonOSDAnswered)
	wantOSDs(t, osdsOfConnection(t, p), metav1.ConditionTrue, v1alpha1.ReasonOSDAnswered)
}

func TestOtherFailuresDoNotBlameTheOSDs(t *testing.T) {
	for name, tc := range map[string]struct {
		stats map[string]*PoolStats
		err   error
	}{
		"the monitors timed out": {err: fmt.Errorf("unable to run ceph df: %w", cephCode(-110))},
		"no osd caps":            {err: fmt.Errorf("rbd: %w", osdError("rbd", cephCode(-1)))},
		"the login failed":       {err: &cephconn.LoginLimitedError{Name: "ceph", LastErr: cephCode(-110)}},
		"the pool is gone":       {stats: map[string]*PoolStats{"rbd": nil}},
	} {
		t.Run(name, func(t *testing.T) {
			reader := &fakeReader{stats: map[string]map[string]*PoolStats{"user-ceph": tc.stats}, err: tc.err}
			p := newPublisher(t, reader, connection("ceph"), rbdClass("rbd", "ceph", "rbd"))

			syncAt(t, p, time.Now())

			wantOSDs(t, osdsOfClass(t, p, "rbd"), metav1.ConditionUnknown, v1alpha1.ReasonOSDCheckFailed)
			wantOSDs(t, osdsOfConnection(t, p), metav1.ConditionUnknown, v1alpha1.ReasonOSDCheckFailed)
			if got := p.osdsReachable(); len(got) != 0 {
				t.Errorf("the metric is exported without a verdict: %v", got)
			}
		})
	}
}

func TestReadSkippedByTheLoginLimitKeepsTheVerdict(t *testing.T) {
	reader := &fakeReader{err: silentOSD("rbd")}
	p := newPublisher(t, reader, connection("ceph"), rbdClass("rbd", "ceph", "rbd"))
	syncAt(t, p, time.Now())

	reader.err = &cephconn.LoginLimitedError{Name: "ceph"}
	syncAt(t, p, time.Now().Add(time.Minute))

	wantOSDs(t, osdsOfClass(t, p, "rbd"), metav1.ConditionFalse, conditions.ReasonUnreachable)
	if got, ok := p.osdsReachable()[poolKey{"ceph", "rbd"}]; !ok || got {
		t.Errorf("metric = %v, %v; want 0", got, ok)
	}
}

func TestClassWithoutItsConnectionIsNotChecked(t *testing.T) {
	p := newPublisher(t, &fakeReader{}, rbdClass("rbd", "gone", "rbd"))

	syncAt(t, p, time.Now())

	wantOSDs(t, osdsOfClass(t, p, "rbd"), metav1.ConditionUnknown, v1alpha1.ReasonOSDCheckFailed)
}

func TestConnectionWithoutRBDClassesLosesTheCondition(t *testing.T) {
	class := rbdClass("rbd", "ceph", "rbd")
	p := newPublisher(t, &fakeReader{err: silentOSD("rbd")}, connection("ceph"), class)
	syncAt(t, p, time.Now())
	wantOSDs(t, osdsOfConnection(t, p), metav1.ConditionFalse, conditions.ReasonUnreachable)

	if err := p.Client.Delete(context.Background(), class); err != nil {
		t.Fatal(err)
	}
	syncAt(t, p, time.Now().Add(time.Minute))

	if got := osdsOfConnection(t, p); got != nil {
		t.Errorf("the condition stayed: %v", got)
	}
	if got := p.osdsReachable(); len(got) != 0 {
		t.Errorf("the metric stayed: %v", got)
	}
}

func TestUserKeyIsNotPublished(t *testing.T) {
	conn := connection("ceph")
	conn.Spec.UserKey = "AQBsecretsecretsecret=="
	p := newPublisher(t, &fakeReader{err: osdError("rbd", fmt.Errorf("key %s: %w", conn.Spec.UserKey, cephCode(-110)))}, conn, rbdClass("rbd", "ceph", "rbd"))

	syncAt(t, p, time.Now())

	got := osdsOfClass(t, p, "rbd")
	wantOSDs(t, got, metav1.ConditionFalse, conditions.ReasonUnreachable)
	if strings.Contains(got.Message, conn.Spec.UserKey) {
		t.Errorf("the message has the key: %q", got.Message)
	}
}

// The verdict is written even when the read used up all of its time.
func TestVerdictOfAReadThatRanOutOfTimeIsWritten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPublisher(t, readerFunc(func(ctx context.Context, _ cephconn.Credentials, _ []string, _ bool) (map[string]*PoolStats, error) {
			reads := &poolReads{}
			reads.fail(silentOSD("fast"))
			<-ctx.Done()
			return reads.result(ctx, ctx.Err())
		}), connection("ceph"), rbdClass("rbd", "ceph", "rbd"), rbdClass("fast", "ceph", "fast"))
		p.Client = ctxClient{p.Client}

		syncAt(t, p, time.Now())

		wantOSDs(t, osdsOfClass(t, p, "fast"), metav1.ConditionFalse, conditions.ReasonUnreachable)
		wantOSDs(t, osdsOfClass(t, p, "rbd"), metav1.ConditionUnknown, v1alpha1.ReasonOSDCheckFailed)
		wantOSDs(t, osdsOfConnection(t, p), metav1.ConditionFalse, conditions.ReasonUnreachable)
	})
}

// ctxClient refuses requests with a finished context, as the real client does
// and the fake one does not.
type ctxClient struct{ client.Client }

func (c ctxClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.Client.Get(ctx, key, obj, opts...)
}
