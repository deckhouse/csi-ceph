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
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/cephconn"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/internal"
	"github.com/deckhouse/sds-common-lib/conditions"
)

const probeTestFSID = "2f6c5e0a-1b52-4a0f-9a8e-0d3c1c6f7b11"

type radosError int

func (e radosError) Error() string {
	return fmt.Sprintf("rados: ret=%d, %s", int(e), syscall.Errno(-int(e)).Error())
}

func (e radosError) ErrorCode() int { return int(e) }

type fakeMonitorProbe struct {
	calls []cephconn.Credentials
	fsid  string
	err   error
	hook  func()
}

func (f *fakeMonitorProbe) Probe(_ context.Context, creds cephconn.Credentials) (string, error) {
	f.calls = append(f.calls, creds)
	if f.hook != nil {
		f.hook()
	}
	if f.err != nil {
		return "", f.err
	}
	return f.fsid, nil
}

func probeTestConnection(generation int64) *v1alpha1.CephClusterConnection {
	return &v1alpha1.CephClusterConnection{
		ObjectMeta: metav1.ObjectMeta{Name: "ceph", UID: "uid-ceph", Generation: generation},
		Spec: v1alpha1.CephClusterConnectionSpec{
			ClusterID: probeTestFSID,
			Monitors:  []string{"10.0.0.1:6789", "10.0.0.2:6789"},
			UserID:    "csi",
			UserKey:   "AQBsecretkey==",
		},
	}
}

func newTestProber(probe *fakeMonitorProbe, now *time.Time) *BackendProber {
	clock := func() time.Time { return *now }
	return &BackendProber{Probe: probe, Limiter: conditions.ProbeLimiter{Now: clock}, Now: clock}
}

func TestClassifyBackendError(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, conditions.ReasonReconciled},
		{"key refused at connect", fmt.Errorf("unable to connect to the Ceph monitors: %w", radosError(-int(syscall.EPERM))), conditions.ReasonAuthenticationFailed},
		{"read refused after login", fmt.Errorf("unable to run ceph fsid: %w", radosError(-int(syscall.EACCES))), conditions.ReasonAuthenticationFailed},
		{"monitors time out", fmt.Errorf("unable to connect to the Ceph monitors: %w", radosError(-int(syscall.ETIMEDOUT))), conditions.ReasonUnreachable},
		{"probe deadline", context.DeadlineExceeded, conditions.ReasonUnreachable},
		{"controller built without librados", errors.New("the controller is built without the Ceph client"), conditions.ReasonUnreachable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := conditions.BackendReason(classifyBackendError(tt.err)); got != tt.want {
				t.Fatalf("reason %q, want %q", got, tt.want)
			}
		})
	}
}

func TestBackendProberProbesOnTheLimiterSchedule(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	probe := &fakeMonitorProbe{fsid: probeTestFSID}
	prober := newTestProber(probe, &now)
	conn := probeTestConnection(1)

	got := prober.check(context.Background(), conn)
	if !got.probed || got.err != nil || got.fsid != probeTestFSID || got.wait != conditions.DefaultProbeInterval {
		t.Fatalf("first check = %+v; want a passed probe due again in %s", got, conditions.DefaultProbeInterval)
	}
	want := []cephconn.Credentials{{Name: "ceph", Monitors: conn.Spec.Monitors, UserID: "csi", UserKey: "AQBsecretkey=="}}
	if !slices.EqualFunc(probe.calls, want, func(a, b cephconn.Credentials) bool {
		return a.Name == b.Name && slices.Equal(a.Monitors, b.Monitors) && a.UserID == b.UserID && a.UserKey == b.UserKey
	}) {
		t.Fatalf("probed with %+v, want %+v", probe.calls, want)
	}

	now = now.Add(2 * time.Minute)
	got = prober.check(context.Background(), conn)
	if len(probe.calls) != 1 || !got.probed || got.wait != 3*time.Minute {
		t.Fatalf("check 2 minutes later: %d probes, %+v; want the last verdict and a wait of 3m", len(probe.calls), got)
	}

	changed := probeTestConnection(2)
	probe.err = radosError(-int(syscall.EPERM))
	got = prober.check(context.Background(), changed)
	if len(probe.calls) != 2 || conditions.BackendReason(got.err) != conditions.ReasonAuthenticationFailed {
		t.Fatalf("check of a changed spec: %d probes, %+v; want a new probe that failed with AuthenticationFailed", len(probe.calls), got)
	}

	now = now.Add(5 * time.Minute)
	probe.err = nil
	got = prober.check(context.Background(), changed)
	if len(probe.calls) != 3 || !got.probed || got.err != nil {
		t.Fatalf("check after the interval: %d probes, %+v; want a new probe that passed", len(probe.calls), got)
	}
}

func TestBackendProberWaitsForTheMinimalIntervalAfterAChange(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	probe := &fakeMonitorProbe{fsid: probeTestFSID}
	prober := newTestProber(probe, &now)

	prober.check(context.Background(), probeTestConnection(1))
	now = now.Add(20 * time.Second)
	got := prober.check(context.Background(), probeTestConnection(2))
	if len(probe.calls) != 1 || got.probed || got.wait != 40*time.Second {
		t.Fatalf("check of a spec changed 20s after the probe: %d probes, %+v; want no verdict for it and a wait of 40s", len(probe.calls), got)
	}
}

func TestBackendProberRecordsNothingWhenTheReconcileIsCancelled(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	probe := &fakeMonitorProbe{err: context.Canceled, hook: cancel}
	prober := newTestProber(probe, &now)

	if got := prober.check(ctx, probeTestConnection(1)); got.probed || got.wait != 0 {
		t.Fatalf("cancelled check = %+v; want no verdict", got)
	}
	probe.err, probe.hook, probe.fsid = nil, nil, probeTestFSID
	if got := prober.check(context.Background(), probeTestConnection(1)); len(probe.calls) != 2 || !got.probed {
		t.Fatalf("check after a cancelled one: %d probes, %+v; want a new probe", len(probe.calls), got)
	}
}

func TestBackendProberAndTheLoginLimitOfThePool(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	t.Run("a login of another user of the pool", func(t *testing.T) {
		probe := &fakeMonitorProbe{err: &cephconn.LoginLimitedError{Name: "ceph", NextLogin: now.Add(25 * time.Second)}}
		prober := newTestProber(probe, &now)
		got := prober.check(context.Background(), probeTestConnection(1))
		if got.probed || got.wait != 26*time.Second {
			t.Fatalf("check = %+v; want no verdict and a retry after the next login is allowed", got)
		}
		probe.err, probe.fsid = nil, probeTestFSID
		if got := prober.check(context.Background(), probeTestConnection(1)); len(probe.calls) != 2 || !got.probed {
			t.Fatalf("retry: %d probes, %+v; want a new probe", len(probe.calls), got)
		}
	})

	t.Run("a failed login of the same credentials", func(t *testing.T) {
		refused := fmt.Errorf("unable to connect to the Ceph monitors: %w", radosError(-int(syscall.EPERM)))
		probe := &fakeMonitorProbe{err: &cephconn.LoginLimitedError{Name: "ceph", NextLogin: now.Add(25 * time.Second), LastErr: refused}}
		prober := newTestProber(probe, &now)
		got := prober.check(context.Background(), probeTestConnection(1))
		if !got.probed || conditions.BackendReason(got.err) != conditions.ReasonAuthenticationFailed || got.err.Error() != refused.Error() {
			t.Fatalf("check = %+v; want the failed login as the verdict", got)
		}
	})
}

func TestBackendProberForgetsADeletedConnection(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	probe := &fakeMonitorProbe{fsid: probeTestFSID}
	prober := newTestProber(probe, &now)

	prober.check(context.Background(), probeTestConnection(1))
	prober.Forget("uid-ceph")
	if got := prober.check(context.Background(), probeTestConnection(1)); len(probe.calls) != 2 || !got.probed {
		t.Fatalf("check after Forget: %d probes, %+v; want a new probe", len(probe.calls), got)
	}
}

func TestConnectionStatusFollowsTheStages(t *testing.T) {
	ctx := context.Background()
	refused := classifyBackendError(fmt.Errorf("unable to connect to the Ceph monitors 10.0.0.1:6789 as client.csi with key AQBsecretkey==: %w", radosError(-int(syscall.EPERM))))
	unreachable := classifyBackendError(fmt.Errorf("unable to connect to the Ceph monitors: %w", radosError(-int(syscall.ETIMEDOUT))))
	inUse := &secretInUseError{message: "2 PersistentVolumes still use the secret", volumesHold: true}

	type want struct {
		configApplied, backendReady, ready metav1.ConditionStatus
		readyReason, backendReason         string
		phase                              string
	}
	for _, tt := range []struct {
		name    string
		err     error
		backend backendStatus
		want    want
	}{
		{
			name:    "probe passed",
			backend: passedProbe,
			want:    want{metav1.ConditionTrue, metav1.ConditionTrue, metav1.ConditionTrue, conditions.ReasonReconciled, conditions.ReasonReconciled, internal.PhaseCreated},
		},
		{
			name:    "key refused",
			backend: backendStatus{probed: true, err: refused, wait: time.Minute},
			want:    want{metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionFalse, conditions.ReasonAuthenticationFailed, conditions.ReasonAuthenticationFailed, internal.PhaseFailed},
		},
		{
			name:    "monitors unreachable",
			backend: backendStatus{probed: true, err: unreachable, wait: time.Minute},
			want:    want{metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionFalse, conditions.ReasonUnreachable, conditions.ReasonUnreachable, internal.PhaseFailed},
		},
		{
			name:    "changed spec not probed yet",
			backend: backendStatus{wait: 40 * time.Second},
			want:    want{metav1.ConditionTrue, metav1.ConditionUnknown, metav1.ConditionUnknown, conditions.ReasonPending, conditions.ReasonPending, ""},
		},
		{
			name: "reconcile failed",
			err:  errors.New("unable to update the ConfigMap"),
			want: want{metav1.ConditionFalse, metav1.ConditionFalse, metav1.ConditionFalse, conditions.ReasonReconcileFailed, conditions.ReasonWaitingForDependency, internal.PhaseFailed},
		},
		{
			name: "config still being written",
			err:  errConfigPending,
			want: want{metav1.ConditionUnknown, "", metav1.ConditionUnknown, conditions.ReasonPending, "", ""},
		},
		{
			name: "deletion held by volumes",
			err:  inUse,
			want: want{"", "", metav1.ConditionFalse, v1alpha1.ReasonPersistentVolumesExist, "", internal.PhaseFailed},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cc := probeTestConnection(3)
			cl := newStatusTestClient(t, cc)
			if err := updateCephClusterConnectionStatus(ctx, cl, nil, cc, tt.err, "Successfully reconciled", tt.backend); err != nil {
				t.Fatalf("updating status: %v", err)
			}
			got := &v1alpha1.CephClusterConnection{}
			if err := cl.Get(ctx, client.ObjectKey{Name: cc.Name}, got); err != nil {
				t.Fatal(err)
			}
			conds := got.Status.Conditions
			check := func(condType string, status metav1.ConditionStatus, reason string) {
				t.Helper()
				c := conditions.Get(conds, condType)
				if status == "" {
					if c != nil {
						t.Errorf("%s = %+v; want it absent", condType, *c)
					}
					return
				}
				if c == nil || c.Status != status || (reason != "" && c.Reason != reason) || c.ObservedGeneration != 3 {
					t.Errorf("%s = %+v; want %s/%s at generation 3", condType, c, status, reason)
				}
				if c != nil && strings.Contains(c.Message, "AQBsecretkey==") {
					t.Errorf("%s message carries the key: %q", condType, c.Message)
				}
			}
			check(conditions.TypeConfigApplied, tt.want.configApplied, "")
			check(conditions.TypeBackendReady, tt.want.backendReady, tt.want.backendReason)
			check(v1alpha1.ConditionTypeReady, tt.want.ready, tt.want.readyReason)
			if got.Status.Phase != tt.want.phase {
				t.Errorf("phase %q, want %q", got.Status.Phase, tt.want.phase)
			}
			if ready := conditions.Get(conds, v1alpha1.ConditionTypeReady); ready == nil || got.Status.Reason != ready.Message {
				t.Errorf("status.reason %q does not repeat the Ready message", got.Status.Reason)
			}
		})
	}
}

func TestConnectionRecordsBackendTransitionsAsReadyEvents(t *testing.T) {
	ctx := context.Background()
	cc := probeTestConnection(1)
	cl := newStatusTestClient(t, cc)
	rec := events.NewFakeRecorder(10)
	unreachable := classifyBackendError(fmt.Errorf("unable to connect to the Ceph monitors: %w", radosError(-int(syscall.ETIMEDOUT))))

	steps := []struct {
		name    string
		backend backendStatus
		want    string
	}{
		{"passes", passedProbe, "Normal " + conditions.ReasonReconciled},
		{"loses the monitors", backendStatus{probed: true, err: unreachable}, "Warning " + conditions.ReasonUnreachable},
		{"stays unreachable", backendStatus{probed: true, err: unreachable}, ""},
		{"recovers", passedProbe, "Normal " + conditions.ReasonReconciled},
	}
	for _, s := range steps {
		if err := updateCephClusterConnectionStatus(ctx, cl, rec, cc, nil, "ok", s.backend); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		got := drainEvents(rec)
		switch {
		case s.want == "" && len(got) != 0:
			t.Errorf("%s: Events %q; want none", s.name, got)
		case s.want != "" && (len(got) != 1 || !strings.HasPrefix(got[0], s.want+" ")):
			t.Errorf("%s: Events %q; want one %q", s.name, got, s.want)
		}
	}
}
