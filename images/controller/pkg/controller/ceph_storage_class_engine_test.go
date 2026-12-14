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
	"testing"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	storagev1alpha1 "github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/config"
	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/inuse"
	"github.com/deckhouse/sds-common-lib/logger"
)

// newCephEngineTestClient returns a fake client that also registers the
// VolumeSnapshotClass scheme and a RESTMapper resolving it, for the tests in
// this file that exercise the snapshotclass engine's CRD-present path: the
// engine discovers that API through the RESTMapper, which a fake client does
// not otherwise configure from the scheme alone.
func newCephEngineTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()

	scheme := apiruntime.NewScheme()
	for _, add := range []func(*apiruntime.Scheme) error{clientgoscheme.AddToScheme, storagev1alpha1.AddToScheme, snapshotv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatalf("adding scheme: %v", err)
		}
	}

	snapshotGV := schema.GroupVersion{Group: snapshotv1.GroupName, Version: snapshotv1.SchemeGroupVersion.Version}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{snapshotGV})
	mapper.Add(snapshotGV.WithKind("VolumeSnapshotClass"), meta.RESTScopeRoot)

	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(mapper).
		WithStatusSubresource(&storagev1alpha1.CephStorageClass{}, &storagev1alpha1.CephClusterConnection{}).
		WithObjects(objs...).
		Build()
}

// readyCephConnection is cephConnectionWithReady with the module's usual Ready
// verdict, for tests that only need a connection out of the way.
func readyCephConnection() *storagev1alpha1.CephClusterConnection {
	return cephConnectionWithReady(1, &metav1.Condition{
		Type: storagev1alpha1.ConditionTypeReady, Status: metav1.ConditionTrue,
		Reason: conditions.ReasonReconciled, ObservedGeneration: 1,
	})
}

// TestStorageClassDeleteIsBlockedWhileInUse pins the behaviour the shared
// engine adds that the module's own reconcile functions never had: deleting a
// CephStorageClass whose StorageClass is still used by a PersistentVolume must
// not delete the StorageClass, and must report inuse.Error so the caller
// selects a longer requeue.
func TestStorageClassDeleteIsBlockedWhileInUse(t *testing.T) {
	const controllerNamespace = "d8-csi-ceph"
	ctx := context.Background()
	log := logger.NewNop()

	cc := readyCephConnection()
	cephSC := cephClassForConnectionTest()
	cl := newCephEngineTestClient(t, cephSC, cc)

	// A first, normal pass creates the StorageClass and adds the finalizer.
	if _, _, err := RunStorageClassEventReconcile(ctx, cl, cl, log, cephSC, controllerNamespace, nil); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}

	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-1"},
		Spec: corev1.PersistentVolumeSpec{
			StorageClassName: cephSC.Name,
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: CephStorageClassRBDProvisioner},
			},
		},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound},
	}
	if err := cl.Create(ctx, pv); err != nil {
		t.Fatalf("creating the PersistentVolume: %v", err)
	}

	if err := cl.Delete(ctx, cephSC); err != nil {
		t.Fatalf("deleting the CephStorageClass: %v", err)
	}
	if err := cl.Get(ctx, client.ObjectKey{Name: cephSC.Name}, cephSC); err != nil {
		t.Fatalf("reading back: %v", err)
	}

	shouldRequeue, _, err := RunStorageClassEventReconcile(ctx, cl, cl, log, cephSC, controllerNamespace, nil)
	if !inuse.IsInUse(err) {
		t.Fatalf("err = %v, want an inuse.Error", err)
	}
	if !shouldRequeue {
		t.Error("shouldRequeue = false, want true: the PV still needs the class")
	}

	sc := &v1.StorageClass{}
	if err := cl.Get(ctx, client.ObjectKey{Name: cephSC.Name}, sc); err != nil {
		t.Fatalf("the StorageClass must survive a blocked deletion: %v", err)
	}
	if err := cl.Get(ctx, client.ObjectKey{Name: cephSC.Name}, cephSC); err != nil {
		t.Fatalf("reading back the CephStorageClass: %v", err)
	}
	if len(cephSC.Finalizers) == 0 {
		t.Error("the CephStorageClass must keep its finalizer while the StorageClass is blocked from deletion")
	}
}

// TestStorageClassRecreateIsBlockedWhileInUse pins the same protection on the
// recreate path: an immutable field change (here reclaimPolicy) used to delete
// and recreate the StorageClass unconditionally. The shared engine's default
// DeleteWhenUnused policy must refuse it while a PersistentVolume still
// depends on the existing StorageClass.
func TestStorageClassRecreateIsBlockedWhileInUse(t *testing.T) {
	const controllerNamespace = "d8-csi-ceph"
	ctx := context.Background()
	log := logger.NewNop()

	cc := readyCephConnection()
	cephSC := cephClassForConnectionTest()
	cl := newCephEngineTestClient(t, cephSC, cc)

	if _, _, err := RunStorageClassEventReconcile(ctx, cl, cl, log, cephSC, controllerNamespace, nil); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}

	original := &v1.StorageClass{}
	if err := cl.Get(ctx, client.ObjectKey{Name: cephSC.Name}, original); err != nil {
		t.Fatalf("reading back the StorageClass: %v", err)
	}

	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-1"},
		Spec: corev1.PersistentVolumeSpec{
			StorageClassName: cephSC.Name,
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: CephStorageClassRBDProvisioner},
			},
		},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound},
	}
	if err := cl.Create(ctx, pv); err != nil {
		t.Fatalf("creating the PersistentVolume: %v", err)
	}

	cephSC.Spec.ReclaimPolicy = "Retain"
	if err := cl.Update(ctx, cephSC); err != nil {
		t.Fatalf("updating the CephStorageClass: %v", err)
	}

	shouldRequeue, _, err := RunStorageClassEventReconcile(ctx, cl, cl, log, cephSC, controllerNamespace, nil)
	if !inuse.IsInUse(err) {
		t.Fatalf("err = %v, want an inuse.Error", err)
	}
	if !shouldRequeue {
		t.Error("shouldRequeue = false, want true")
	}

	sc := &v1.StorageClass{}
	if err := cl.Get(ctx, client.ObjectKey{Name: cephSC.Name}, sc); err != nil {
		t.Fatalf("reading back the StorageClass: %v", err)
	}
	if *sc.ReclaimPolicy != *original.ReclaimPolicy {
		t.Errorf("reclaimPolicy = %q, want the recreate to have been refused and the original %q kept", *sc.ReclaimPolicy, *original.ReclaimPolicy)
	}
	if sc.UID != original.UID {
		t.Error("the StorageClass was recreated (UID changed) despite being in use")
	}
}

// TestVolumeSnapshotClassReleasesLegacyFinalizerOnDelete pins the upgrade
// hazard fixed by releaseLegacyVolumeSnapshotClassFinalizer: a
// VolumeSnapshotClass created by a release before the shared engine carried
// the controller's own finalizer, which the engine's Delete does not know how
// to release. Without the release step the object would stay in Terminating
// forever once a delete request was issued.
func TestVolumeSnapshotClassReleasesLegacyFinalizerOnDelete(t *testing.T) {
	ctx := context.Background()

	cephSC := cephClassForConnectionTest()
	vsClass := &unstructured.Unstructured{}
	vsClass.SetGroupVersionKind(volumeSnapshotClassGVK)
	vsClass.SetName(cephSC.Name)
	vsClass.SetLabels(map[string]string{CephStorageClassManagedLabelKey: CephStorageClassManagedLabelValue})
	vsClass.SetFinalizers([]string{CephStorageClassControllerFinalizerName})
	vsClass.Object["driver"] = CephStorageClassRBDProvisioner
	vsClass.Object["deletionPolicy"] = "Delete"
	cl := newCephEngineTestClient(t, cephSC, vsClass)

	shouldRequeue, _, err := reconcileVolumeSnapshotClassDeleteFunc(ctx, cl, cl, cephSC)
	if err != nil {
		t.Fatalf("reconcileVolumeSnapshotClassDeleteFunc: %v", err)
	}
	if shouldRequeue {
		t.Error("shouldRequeue = true, want false: nothing should still be blocking the deletion")
	}

	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(volumeSnapshotClassGVK)
	err = cl.Get(ctx, client.ObjectKey{Name: cephSC.Name}, got)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("err = %v, want the VolumeSnapshotClass to be gone", err)
	}
}

// TestVolumeSnapshotClassForeignDriverDoesNotBlockStorageClass pins that a
// foreign VolumeSnapshotClass of the same name - one with a different driver,
// so storageclass.Reconcile would reject it outright - does not make an
// otherwise healthy CephStorageClass unready: snapshotting is optional, the
// StorageClass itself still works.
func TestVolumeSnapshotClassForeignDriverDoesNotBlockStorageClass(t *testing.T) {
	ctx := context.Background()

	cephSC := cephClassForConnectionTest()
	foreign := &snapshotv1.VolumeSnapshotClass{
		ObjectMeta: metav1.ObjectMeta{Name: cephSC.Name},
		Driver:     "someone-elses-driver",
	}
	cl := newCephEngineTestClient(t, cephSC, foreign)

	shouldRequeue, msg, err := reconcileVolumeSnapshotClass(ctx, cl, cephSC, "cluster-id", "d8-csi-ceph")
	if err != nil {
		t.Fatalf("reconcileVolumeSnapshotClass: %v, want no error for a foreign class", err)
	}
	if shouldRequeue {
		t.Error("shouldRequeue = true, want false")
	}
	if msg == "" {
		t.Error("the foreign ownership should still be reported in msg")
	}

	got := &snapshotv1.VolumeSnapshotClass{}
	if err := cl.Get(ctx, client.ObjectKey{Name: cephSC.Name}, got); err != nil {
		t.Fatalf("the foreign VolumeSnapshotClass must be left untouched: %v", err)
	}
	if got.Driver != "someone-elses-driver" {
		t.Errorf("driver = %q, the foreign class was overwritten", got.Driver)
	}
}

// TestRequeueAfterForStorageClass pins that an inuse.Error always gets the
// fixed, longer interval regardless of the module's configured one, while any
// other reason to requeue keeps using the configured interval.
func TestRequeueAfterForStorageClass(t *testing.T) {
	cfg := config.Options{RequeueStorageClassInterval: 5}

	if got := requeueAfterForStorageClass(cfg, errors.New("some other failure")); got != 5*time.Second {
		t.Errorf("requeueAfter = %s, want the configured 5s", got)
	}

	inUseErr := &inuse.Error{Resource: "StorageClass sc-1", Usage: inuse.Usage{}}
	if got := requeueAfterForStorageClass(cfg, inUseErr); got != inUseRequeueInterval {
		t.Errorf("requeueAfter = %s, want the fixed %s", got, inUseRequeueInterval)
	}

	wrapped := errors.Join(errors.New("context"), inUseErr)
	if got := requeueAfterForStorageClass(cfg, wrapped); got != inUseRequeueInterval {
		t.Errorf("requeueAfter = %s, want the fixed interval even when wrapped", got)
	}
}
