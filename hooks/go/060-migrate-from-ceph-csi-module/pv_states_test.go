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

package hooks_common

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/csi-ceph/api/v1alpha1"
	oldApi "github.com/deckhouse/csi-ceph/hooks/go/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/hooks/go/funcs"
)

const (
	deletePolicy = corev1.PersistentVolumeReclaimDelete
	retainPolicy = corev1.PersistentVolumeReclaimRetain

	newerBackup = "20250601-000000"
)

// pvState is one row of the table of everything the hook may find under the name
// of a PersistentVolume. The table is the product of the columns below:
//
//	presence      | live        | in the cluster
//	              | terminating | being deleted, kept by its finalizer
//	              | missing     | deleted before the hook starts
//	              | vanishing   | deleted by somebody after the hook has listed it
//	              | replaced    | another Ceph volume has the name
//	phase         | Bound, Released, Failed
//	mark          | valid       | the annotation of the migration with the UID of the PV
//	              | invalid     | the annotation with another UID
//	              | none        | no annotation: an older release, or not touched
//	backup        | none        |
//	              | pending     | an interrupted run
//	              | completed   | a run that has created the PV anew
//	              | several     | two pending ones
//	              | partly      | the same, but the newer one is completed
//	claim         | same        | the PVC of the claimRef, with its UID
//	              | lost        | the same, in the phase Lost
//	              | missing     | no PVC
//	              | recreated   | a PVC of this name with another UID
//	              | no UID      | a PVC of this name, the claimRef has no UID
//	              | no claimRef |
//	policy        | Delete, Retain, of the PV
//	backup policy | Delete, Retain, of the newest backup
//	older policy  | Delete, Retain, of the older one of two backups
//	secret        | old         | the PV has to be migrated
//	              | new         | it has been
//
// Only what cannot be told apart is left out: a missing PV has no phase, mark,
// policy or secret, and a backup that does not exist has no policy.
type pvState struct {
	presence, phase, mark, backup, claim, secret string
	policy, backupPolicy, olderPolicy            corev1.PersistentVolumeReclaimPolicy
}

func pvStates() []pvState {
	var states []pvState
	policies := []corev1.PersistentVolumeReclaimPolicy{deletePolicy, retainPolicy}
	for _, presence := range []string{"live", "terminating", "missing", "vanishing", "replaced"} {
		for _, phase := range []string{"Bound", "Released", "Failed"} {
			for _, mark := range []string{"none", "valid", "invalid"} {
				for _, backup := range []string{"none", "pending", "completed", "several", "partly"} {
					for _, claim := range []string{"same", "lost", "missing", "recreated", "no UID", "no claimRef"} {
						for _, secret := range []string{"old", "new"} {
							for _, policy := range policies {
								for i := range 4 {
									backupPolicy, olderPolicy := policies[i&1], policies[i>>1]
									if presence == "missing" && (phase != "Bound" || mark != "none" || secret != "old" || policy != deletePolicy) ||
										backup == "none" && backupPolicy != deletePolicy ||
										backup != "several" && backup != "partly" && olderPolicy != deletePolicy {
										continue
									}
									states = append(states, pvState{presence, phase, mark, backup, claim, secret, policy, backupPolicy, olderPolicy})
								}
							}
						}
					}
				}
			}
		}
	}
	return states
}

func (s pvState) objects(t *testing.T, name string) (*corev1.PersistentVolume, []client.Object) {
	t.Helper()
	claimed := func(pv *corev1.PersistentVolume) *corev1.PersistentVolume {
		switch s.claim {
		case "no UID":
			pv.Spec.ClaimRef.UID = ""
		case "no claimRef":
			pv.Spec.ClaimRef = nil
		}
		return pv
	}
	backedUp := func(date string, policy corev1.PersistentVolumeReclaimPolicy) client.Object {
		backup := backupObject(t, date, claimed(interruptedVolume(name, "ceph-rbd", "rbd.csi.ceph.com", policy, true)))
		if s.backup == "completed" || s.backup == "partly" && date == newerBackup {
			backup.Labels[funcs.PVRecreatedSuccesfullyLabelKey] = funcs.LabelValueTrue
		}
		return backup
	}

	pv := interruptedVolume(name, "ceph-rbd", "rbd.csi.ceph.com", s.policy, true)
	pv.Status.Phase = corev1.PersistentVolumePhase(s.phase)
	if s.presence == "replaced" {
		pv.Spec.CSI.VolumeHandle, pv.Spec.ClaimRef.UID = "other-"+name, types.UID("other-"+name)
	}
	if s.secret == "new" {
		for _, ref := range []*corev1.SecretReference{pv.Spec.CSI.NodeStageSecretRef, pv.Spec.CSI.ControllerExpandSecretRef} {
			ref.Namespace, ref.Name = funcs.ModuleNamespace, interruptedSecret
		}
		pv.Annotations[funcs.PVAnnotationProvisionerDeletionSecretNamespace] = funcs.ModuleNamespace
		pv.Annotations[funcs.PVAnnotationProvisionerDeletionSecretName] = interruptedSecret
	}
	switch s.mark {
	case "valid":
		pv.Annotations[funcs.PVAnnotationOriginalReclaimPolicy] = fmt.Sprintf(`{"policy":"Delete","uid":%q}`, pv.UID)
	case "invalid":
		pv.Annotations[funcs.PVAnnotationOriginalReclaimPolicy] = `{"policy":"Delete","uid":"somebody"}`
	}
	if s.presence == "terminating" {
		now := metav1.Now()
		pv.DeletionTimestamp = &now
	}

	var objects []client.Object
	pvc := claimOf(pv)
	switch s.claim {
	case "lost":
		pvc.Status.Phase = corev1.ClaimLost
	case "recreated", "no UID":
		pvc.UID = types.UID("recreated-" + name)
	}
	if s.claim != "missing" && s.claim != "no claimRef" {
		objects = append(objects, pvc)
	}
	pv = claimed(pv)
	if s.presence != "missing" {
		objects = append(objects, pv)
	}
	if s.backup != "none" {
		objects = append(objects, backedUp(newerBackup, s.backupPolicy))
	}
	if s.backup == "several" || s.backup == "partly" {
		objects = append(objects, backedUp("20250101-000000", s.olderPolicy))
	}
	return pv, objects
}

// The invariant: when CSI comes back, a PV has Delete only if its PVC exists with
// the UID of the claimRef, or if the PV was not touched and has no backup.
// Everything else would let the provisioner delete an image. And nothing turns a
// Retain that somebody may have chosen into Delete, neither one of the PV nor one
// of the backups an interrupted run has left, even when the claim is there.
func TestEveryPVState(t *testing.T) {
	states := pvStates()
	t.Logf("%d states", len(states))
	for _, driverMigrated := range []bool{false, true} {
		t.Run(fmt.Sprintf("driver migrated already=%v", driverMigrated), func(t *testing.T) {
			quiet(t)
			started := BackupTime
			t.Cleanup(func() { BackupTime = started })

			before := make([]*corev1.PersistentVolume, len(states))
			var objects []client.Object
			for i, state := range states {
				pv, stateObjects := state.objects(t, fmt.Sprintf("pv-%04d", i))
				before[i] = pv.DeepCopy()
				objects = append(objects, stateObjects...)
			}
			cluster := newCluster(t, objects...)
			stopCSI(t, cluster)
			setDriverMigrated(t, cluster, driverMigrated)

			vanished := false
			cl := interceptor.NewClient(cluster, interceptor.Funcs{
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					err := cl.List(ctx, list, opts...)
					if _, ok := list.(*corev1.PersistentVolumeList); !ok || vanished || err != nil {
						return err
					}
					// V reads the PVs once more before it changes anything.
					if !driverMigrated && pendingBackupsOfMissingPVs(t, cl) {
						return nil
					}
					vanished = true
					for i, state := range states {
						if state.presence == "vanishing" {
							deleteNow(t, cl, before[i].Name)
						}
					}
					return nil
				},
			})

			for run, hook := range []client.Client{cl, cluster} {
				if run == 1 {
					// As if the first run had failed at its very end.
					setDriverMigrated(t, cluster, driverMigrated)
				}
				BackupTime = started.Add(time.Duration(run) * time.Minute)
				err := migrateFromCephCSIModule(t.Context(), hook)
				if run == 0 && !driverMigrated {
					// Restored PVs have vanished. Deckhouse runs the hook again.
					if err == nil {
						t.Error("no error about the vanished PVs")
					}
					BackupTime = started.Add(time.Second)
					err = migrateFromCephCSIModule(t.Context(), hook)
				}
				if err != nil {
					t.Fatalf("run %d: %v", run, err)
				}
				if !vanished {
					t.Fatal("no PV has vanished, the test proves nothing")
				}
				checkStates(t, cluster, run, states, before, driverMigrated)
			}
		})
	}
}

func checkStates(t *testing.T, cl client.Client, run int, states []pvState, before []*corev1.PersistentVolume, driverMigrated bool) {
	t.Helper()
	pvs, claims, backups := &corev1.PersistentVolumeList{}, &corev1.PersistentVolumeClaimList{}, &v1alpha1.CephMetadataBackupList{}
	for _, list := range []client.ObjectList{pvs, claims, backups} {
		if err := cl.List(t.Context(), list); err != nil {
			t.Fatal(err)
		}
	}
	after, claimUIDs, volumesWithBackup := map[string]*corev1.PersistentVolume{}, map[string]types.UID{}, map[string]bool{}
	for i := range pvs.Items {
		after[pvs.Items[i].Name] = &pvs.Items[i]
	}
	for _, claim := range claims.Items {
		claimUIDs[claim.Namespace+"/"+claim.Name] = claim.UID
	}
	for i := range backups.Items {
		volumesWithBackup[backedUpHandle(t, &backups.Items[i])] = true
	}

	failures, deleted := 0, 0
	for i, state := range states {
		original := before[i]
		fail := func(format string, args ...any) {
			if failures++; failures <= 20 {
				t.Errorf("run %d, %+v: %s", run, state, fmt.Sprintf(format, args...))
			}
		}
		pv := after[original.Name]
		pending := state.backup == "pending" || state.backup == "several" || state.backup == "partly"

		wantGone := state.presence == "missing" && (driverMigrated || !pending) ||
			state.presence == "vanishing" && (driverMigrated || state.phase != "Bound" || state.secret == "new" && !pending)
		if (pv == nil) != wantGone {
			fail("gone %v, want %v", pv == nil, wantGone)
		}
		if pv == nil {
			continue
		}
		if pv.Spec.CSI.VolumeHandle != original.Spec.CSI.VolumeHandle {
			fail("the volume is %s", pv.Spec.CSI.VolumeHandle)
		}

		claimed := false
		if ref := pv.Spec.ClaimRef; ref != nil && ref.UID != "" {
			claimed = claimUIDs[ref.Namespace+"/"+ref.Name] == ref.UID
		}
		untouched := !volumesWithBackup[pv.Spec.CSI.VolumeHandle] &&
			equality.Semantic.DeepEqual(pv.Spec, original.Spec) && equality.Semantic.DeepEqual(pv.Annotations, original.Annotations)
		if pv.Spec.PersistentVolumeReclaimPolicy == deletePolicy {
			deleted++
			if !claimed && !untouched {
				fail("DATA LOSS: Delete without a claim")
			}
		}

		// The rule must not be met by giving Retain to everything.
		handled := pending && state.presence != "replaced" || state.secret == "old"
		known := state.policy == deletePolicy || state.mark == "valid"
		agree := state.backupPolicy == deletePolicy && state.olderPolicy == deletePolicy || !pending || state.presence == "replaced"
		if !driverMigrated && claimed && handled && known && agree && state.presence != "vanishing" && pv.Spec.PersistentVolumeReclaimPolicy != deletePolicy {
			fail("Retain although the claim is there")
		}
		if !driverMigrated && !agree && pv.Spec.PersistentVolumeReclaimPolicy != retainPolicy {
			fail("Delete although a backup has Retain")
		}
		if state.presence != "missing" && !known && pv.Spec.PersistentVolumeReclaimPolicy != retainPolicy {
			fail("Delete although the PV had Retain")
		}
		// The backup under the name of a replaced PV is of another volume.
		if (state.backup == "none" || state.presence == "replaced") && state.secret == "new" && !untouched {
			fail("changed without a backup and without a need")
		}
		if state.presence == "vanishing" && pv.Spec.PersistentVolumeReclaimPolicy != retainPolicy {
			fail("created anew with the policy from before its deletion")
		}
	}
	if failures > 0 {
		t.Errorf("run %d: %d of %d states fail", run, failures, len(states))
	}
	if deleted == 0 {
		t.Error("no PV has Delete, the test proves nothing")
	}
}

func backedUpHandle(t *testing.T, backup *v1alpha1.CephMetadataBackup) string {
	t.Helper()
	pv := decodeBackup(t, backup)
	return pv.Spec.CSI.VolumeHandle
}

func pendingBackupsOfMissingPVs(t *testing.T, cl client.Client) bool {
	t.Helper()
	backups, pvs := &v1alpha1.CephMetadataBackupList{}, &corev1.PersistentVolumeList{}
	for _, list := range []client.ObjectList{backups, pvs} {
		if err := cl.List(t.Context(), list); err != nil {
			t.Fatal(err)
		}
	}
	present := map[string]bool{}
	for _, pv := range pvs.Items {
		present[pv.Name] = true
	}
	for i := range backups.Items {
		if backups.Items[i].Labels[funcs.PVRecreatedSuccesfullyLabelKey] == funcs.LabelValueFalse && !present[decodeBackup(t, &backups.Items[i]).Name] {
			return true
		}
	}
	return false
}

func deleteNow(t *testing.T, cl client.Client, name string) {
	t.Helper()
	pv := &corev1.PersistentVolume{}
	if err := cl.Get(t.Context(), client.ObjectKey{Name: name}, pv); err != nil {
		t.Fatal(err)
	}
	if err := cl.Delete(t.Context(), pv, client.Preconditions{UID: &pv.UID}); client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	if err := cl.Get(t.Context(), client.ObjectKey{Name: name}, pv); apierrors.IsNotFound(err) {
		return
	} else if err != nil {
		t.Fatal(err)
	}
	pv.Finalizers = nil
	if err := cl.Update(t.Context(), pv); err != nil {
		t.Fatal(err)
	}
}

// stopCSI leaves the cluster the way an interrupted migration does.
func stopCSI(t *testing.T, cl client.Client) {
	t.Helper()
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: funcs.ModuleNamespace, Name: "csi-controller-rbd"}}
	if err := cl.Delete(t.Context(), deployment); err != nil {
		t.Fatal(err)
	}
}

func setDriverMigrated(t *testing.T, cl client.Client, migrated bool) {
	t.Helper()
	driver := &oldApi.CephCSIDriver{}
	if err := cl.Get(t.Context(), client.ObjectKey{Name: "ceph"}, driver); err != nil {
		t.Fatal(err)
	}
	driver.Labels = nil
	if migrated {
		driver.Labels = map[string]string{CephCSIMigratedLabel: CephCSIMigratedLabelValueTrue}
	}
	if err := cl.Update(t.Context(), driver); err != nil {
		t.Fatal(err)
	}
}

func policyOf(t *testing.T, cl client.Client, name string) corev1.PersistentVolumeReclaimPolicy {
	t.Helper()
	pv := &corev1.PersistentVolume{}
	if err := cl.Get(t.Context(), client.ObjectKey{Name: name}, pv); err != nil {
		t.Fatal(err)
	}
	return pv.Spec.PersistentVolumeReclaimPolicy
}

// The run that has restored a PV fails before its end, and the PV vanishes.
func TestRestoredPVSurvivesAFailedRun(t *testing.T) {
	quiet(t)
	for _, class := range []string{"ceph-rbd", "class-of-no-driver"} {
		pv := interruptedVolume("pv", class, "rbd.csi.ceph.com", deletePolicy, true)
		claim := claimOf(pv)
		cluster := newCluster(t, claim, backupObject(t, "20250101-000000", pv))
		gone := false
		cl := interceptor.NewClient(cluster, interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				err := cl.List(ctx, list, opts...)
				if pvs, ok := list.(*corev1.PersistentVolumeList); ok && !gone && len(pvs.Items) != 0 {
					gone = true
					deleteNow(t, cl, "pv")
				}
				return err
			},
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if gone {
					return apierrors.NewInternalError(errors.New("test"))
				}
				return cl.Create(ctx, obj, opts...)
			},
		})
		if err := migrateFromCephCSIModule(t.Context(), cl); err == nil || !gone {
			t.Fatalf("%s: gone %v, no error, the test proves nothing", class, gone)
		}
		if err := migrateFromCephCSIModule(t.Context(), cluster); err != nil {
			t.Fatalf("%s: %v", class, err)
		}
		if got := policyOf(t, cluster, "pv"); got != deletePolicy && got != retainPolicy {
			t.Errorf("%s: the policy is %s", class, got)
		}
	}
}

// A claim that cannot be read is not a claim that does not exist.
func TestUnreadableClaimStopsTheHook(t *testing.T) {
	quiet(t)
	for _, driverMigrated := range []bool{false, true} {
		pv, objects := pvState{"live", "Bound", "none", "completed", "same", "new", deletePolicy, deletePolicy, deletePolicy}.objects(t, "pv")
		cluster := newCluster(t, objects...)
		stopCSI(t, cluster)
		setDriverMigrated(t, cluster, driverMigrated)
		cl := interceptor.NewClient(cluster, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return apierrors.NewInternalError(errors.New("test"))
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		})
		if err := migrateFromCephCSIModule(t.Context(), cl); !apierrors.IsInternalError(err) {
			t.Errorf("driver migrated %v: error %v, want the one of the API server", driverMigrated, err)
		}
		if got := policyOf(t, cluster, pv.Name); got != deletePolicy {
			t.Errorf("driver migrated %v: the policy is %s", driverMigrated, got)
		}
	}
}

// With its provisioner at work a Released PV is being deleted as its owner wants.
func TestRunningDriverKeepsItsReleasedPVs(t *testing.T) {
	quiet(t)
	zero := int32(0)
	for _, tt := range []struct {
		name     string
		replicas *int32
		driver   string
		// unchecked: an earlier release has completed the backup.
		unchecked bool
		want      corev1.PersistentVolumeReclaimPolicy
	}{
		{"running", nil, "rbd.csi.ceph.com", false, deletePolicy},
		{"brought back by an earlier release", nil, "rbd.csi.ceph.com", true, retainPolicy},
		{"scaled to zero", &zero, "rbd.csi.ceph.com", false, retainPolicy},
		{"the other driver is running", nil, "cephfs.csi.ceph.com", false, retainPolicy},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pv := interruptedVolume("pv", "class", tt.driver, deletePolicy, false)
			backup := backupObject(t, "20250101-000000", pv.DeepCopy())
			backup.Labels[funcs.PVRecreatedSuccesfullyLabelKey] = funcs.LabelValueTrue
			if !tt.unchecked {
				backup.Annotations = map[string]string{funcs.BackupAnnotationClaimChecked: funcs.LabelValueTrue}
			}
			cluster := newCluster(t, pv, backup)
			setDriverMigrated(t, cluster, true)
			deployment := &appsv1.Deployment{}
			if err := cluster.Get(t.Context(), client.ObjectKey{Namespace: funcs.ModuleNamespace, Name: "csi-controller-rbd"}, deployment); err != nil {
				t.Fatal(err)
			}
			deployment.Spec.Replicas = tt.replicas
			if err := cluster.Update(t.Context(), deployment); err != nil {
				t.Fatal(err)
			}
			if err := migrateFromCephCSIModule(t.Context(), cluster); err != nil {
				t.Fatal(err)
			}
			if got := policyOf(t, cluster, "pv"); got != tt.want {
				t.Errorf("the policy is %s, want %s", got, tt.want)
			}
			if err := cluster.Get(t.Context(), client.ObjectKeyFromObject(backup), backup); err != nil {
				t.Fatal(err)
			}
			if backup.Annotations[funcs.BackupAnnotationClaimChecked] != funcs.LabelValueTrue {
				t.Error("the backup is not marked as checked")
			}
		})
	}
}

// A pending backup may be restored later, so its PV is not done with.
func TestPendingBackupIsNotMarkedAsChecked(t *testing.T) {
	quiet(t)
	pv := interruptedVolume("pv", "class", "rbd.csi.ceph.com", deletePolicy, false)
	backup := backupObject(t, "20250101-000000", pv.DeepCopy())
	cluster := newCluster(t, pv, backup)
	setDriverMigrated(t, cluster, true)
	if err := migrateFromCephCSIModule(t.Context(), cluster); err != nil {
		t.Fatal(err)
	}
	if got := policyOf(t, cluster, "pv"); got != retainPolicy {
		t.Errorf("the policy is %s", got)
	}
	if err := cluster.Get(t.Context(), client.ObjectKeyFromObject(backup), backup); err != nil {
		t.Fatal(err)
	}
	if mark, present := backup.Annotations[funcs.BackupAnnotationClaimChecked]; present {
		t.Errorf("the backup is marked as checked: %s", mark)
	}
}

// The older release scaled prometheus-operator to zero without a record.
func TestPrometheusOperatorLeftAtZeroByAnOlderRelease(t *testing.T) {
	command := funcs.ScaleUpCommand(prometheusOperatorNamespace, prometheusOperatorDeploymentName)
	for _, tt := range []struct {
		name                   string
		oldBackup, newBackup   bool
		driver, driverMigrated bool
		want                   int32
		warning                bool
	}{
		{"interrupted migration", true, false, true, false, 1, false},
		{"interrupted before the first backup", false, false, true, false, 0, true},
		{"only a backup of this release", false, true, true, false, 0, true},
		{"migrated since", true, false, true, true, 0, true},
		{"the driver is gone", true, false, false, false, 0, true},
		{"never migrated", false, false, false, false, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var objects []client.Object
			pv := interruptedVolume("pv", "ceph-rbd", "rbd.csi.ceph.com", deletePolicy, true)
			if tt.oldBackup || tt.newBackup {
				backup := backupObject(t, "20250101-000000", pv.DeepCopy())
				if tt.newBackup {
					backup.Annotations = map[string]string{funcs.BackupAnnotationOperatorReplicas: funcs.LabelValueTrue}
				}
				objects = append(objects, backup, claimOf(pv))
			}
			cluster := newCluster(t, objects...)
			operator := &appsv1.Deployment{}
			key := client.ObjectKey{Namespace: prometheusOperatorNamespace, Name: prometheusOperatorDeploymentName}
			if err := cluster.Get(t.Context(), key, operator); err != nil {
				t.Fatal(err)
			}
			operator.Spec.Replicas = new(int32)
			if err := cluster.Update(t.Context(), operator); err != nil {
				t.Fatal(err)
			}
			setDriverMigrated(t, cluster, tt.driverMigrated)
			if !tt.driver {
				if err := cluster.Delete(t.Context(), &oldApi.CephCSIDriver{ObjectMeta: metav1.ObjectMeta{Name: "ceph"}}); err != nil {
					t.Fatal(err)
				}
			}

			var err error
			printed := capture(t, func() { err = migrateFromCephCSIModule(t.Context(), cluster) })
			if err != nil {
				t.Fatal(err)
			}
			if err := cluster.Get(t.Context(), key, operator); err != nil {
				t.Fatal(err)
			}
			if got := *operator.Spec.Replicas; got != tt.want || len(operator.Annotations) != 0 {
				t.Errorf("%d replicas, want %d, annotations %v", got, tt.want, operator.Annotations)
			}
			if got := strings.Contains(printed, command); got != tt.warning {
				t.Errorf("a warning with the command: %v, want %v", got, tt.warning)
			}
		})
	}
}

// The migration may fail before it gets to prometheus-operator, again and again.
func TestFailedMigrationStillRestoresPrometheusOperator(t *testing.T) {
	quiet(t)
	pv := interruptedVolume("pv", "ceph-rbd", "rbd.csi.ceph.com", deletePolicy, true)
	cluster := newCluster(t, claimOf(pv), backupObject(t, "20250101-000000", pv))
	operator := &appsv1.Deployment{}
	key := client.ObjectKey{Namespace: prometheusOperatorNamespace, Name: prometheusOperatorDeploymentName}
	if err := cluster.Get(t.Context(), key, operator); err != nil {
		t.Fatal(err)
	}
	operator.Spec.Replicas = new(int32)
	if err := cluster.Update(t.Context(), operator); err != nil {
		t.Fatal(err)
	}
	cl := interceptor.NewClient(cluster, interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return apierrors.NewBadRequest("test")
		},
	})
	if err := migrateFromCephCSIModule(t.Context(), cl); err == nil {
		t.Fatal("no error, the test proves nothing")
	}
	if err := cluster.Get(t.Context(), key, operator); err != nil {
		t.Fatal(err)
	}
	if got := *operator.Spec.Replicas; got != 1 {
		t.Errorf("%d replicas, want 1", got)
	}
}

func TestReasonDoesNotCarryTheUserKey(t *testing.T) {
	for reason, want := range map[metav1.StatusReason]string{metav1.StatusReasonInvalid: "reason Invalid", interruptedUserKey: "reason Unknown", "": "reason Unknown"} {
		err := withoutMessage(&apierrors.StatusError{ErrStatus: metav1.Status{Reason: reason}})
		if strings.Contains(fmt.Sprintf("%v %#v", err, err), userKeyPart) || !strings.Contains(err.Error(), want) {
			t.Errorf("want %s, got another reason or the key", want)
		}
	}
}

// Nobody can say when a refusal ends. It must not keep CSI from coming back.
func TestRefusedScaleUpDoesNotBlockHelm(t *testing.T) {
	backoff := funcs.DeploymentBackoff
	funcs.DeploymentBackoff.Duration = time.Millisecond
	t.Cleanup(func() { funcs.DeploymentBackoff = backoff })
	key := client.ObjectKey{Namespace: prometheusOperatorNamespace, Name: prometheusOperatorDeploymentName}
	for name, refusal := range map[string]error{
		"forbidden": apierrors.NewForbidden(appsv1.Resource("deployments"), key.Name, errors.New("policy")),
		"webhook":   apierrors.NewInternalError(errors.New("failed calling webhook")),
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newInterruptedCluster(t)
			replicas := func() int32 {
				operator := &appsv1.Deployment{}
				if err := cluster.Get(t.Context(), key, operator); err != nil {
					t.Fatal(err)
				}
				return *operator.Spec.Replicas
			}
			attempts := 0
			cl := interceptor.NewClient(cluster, interceptor.Funcs{
				Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if operator, ok := obj.(*appsv1.Deployment); ok && operator.Name == key.Name && *operator.Spec.Replicas != 0 {
						attempts++
						return refusal
					}
					return cl.Update(ctx, obj, opts...)
				},
			})
			var err error
			printed := capture(t, func() { err = migrateFromCephCSIModule(t.Context(), cl) })
			if err != nil {
				t.Fatalf("Helm is blocked: %v", err)
			}
			if !strings.Contains(printed, funcs.ScaleUpCommand(key.Namespace, key.Name)) {
				t.Error("no warning with the command")
			}
			if want := map[string]int{"forbidden": 1, "webhook": funcs.DeploymentBackoff.Steps}[name]; attempts != want {
				t.Errorf("%d attempts, want %d", attempts, want)
			}
			if replicas() != 0 {
				t.Fatal("the test proves nothing")
			}

			// The scheduled hook leaves it alone during a migration.
			quiet(t)
			setDriverMigrated(t, cluster, false)
			if err := resumeAfterMigration(t.Context(), cluster); err != nil || replicas() != 0 {
				t.Errorf("scaled up during a migration: %v", err)
			}
			setDriverMigrated(t, cluster, true)
			if err := resumeAfterMigration(t.Context(), cluster); err != nil || replicas() != operatorReplicas {
				t.Errorf("%d replicas, want %d, error %v", replicas(), operatorReplicas, err)
			}
		})
	}
	if err := configResumePrometheusOperator.Validate(); err != nil {
		t.Error(err)
	}
	if configResumePrometheusOperator.OnBeforeHelm != nil || !configResumePrometheusOperator.AllowFailure {
		t.Error("the scheduled hook can hold up the module")
	}
}
