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
	"encoding/json"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	storagev1alpha1 "github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/internal"
	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/logger"
)

type specWrites struct {
	updates int
	patches []string
}

func tracksGeneration(obj client.Object) bool {
	switch obj.(type) {
	case *storagev1alpha1.CephClusterConnection, *storagev1alpha1.CephStorageClass:
		return true
	}
	return false
}

func generationTrackingClient(t *testing.T, writes *specWrites, objs ...client.Object) client.Client {
	t.Helper()

	bumpGeneration := func(ctx context.Context, cl client.WithWatch, obj client.Object) error {
		stored := obj.DeepCopyObject().(client.Object)
		if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), stored); err != nil {
			return err
		}
		stored.SetGeneration(stored.GetGeneration() + 1)
		if err := cl.Update(ctx, stored); err != nil {
			return err
		}
		return cl.Get(ctx, client.ObjectKeyFromObject(obj), obj)
	}

	return fake.NewClientBuilder().
		WithScheme(snapshotUsageScheme(t)).
		WithStatusSubresource(&storagev1alpha1.CephStorageClass{}, &storagev1alpha1.CephClusterConnection{}).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if !tracksGeneration(obj) {
					return cl.Update(ctx, obj, opts...)
				}
				writes.updates++
				if err := cl.Update(ctx, obj, opts...); err != nil {
					return err
				}
				return bumpGeneration(ctx, cl, obj)
			},
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if !tracksGeneration(obj) {
					return cl.Patch(ctx, obj, patch, opts...)
				}
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				writes.patches = append(writes.patches, string(data))
				if err := cl.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				var body map[string]json.RawMessage
				if err := json.Unmarshal(data, &body); err != nil {
					return err
				}
				if _, ok := body["spec"]; !ok {
					return nil
				}
				return bumpGeneration(ctx, cl, obj)
			},
		}).
		Build()
}

func assertNoSpecWrites(t *testing.T, writes *specWrites) {
	t.Helper()
	if writes.updates != 0 {
		t.Errorf("the object was written with %d full Update(s), want a metadata patch", writes.updates)
	}
	for _, p := range writes.patches {
		var body map[string]json.RawMessage
		if err := json.Unmarshal([]byte(p), &body); err != nil {
			t.Fatal(err)
		}
		if _, ok := body["spec"]; ok {
			t.Errorf("patch %s carries the spec", p)
		}
	}
}

func finalizerTestConnection() *storagev1alpha1.CephClusterConnection {
	return &storagev1alpha1.CephClusterConnection{
		ObjectMeta: metav1.ObjectMeta{Name: "cc-1", Generation: 1},
		Spec: storagev1alpha1.CephClusterConnectionSpec{
			ClusterID: "cluster-id",
			Monitors:  []string{"mon1"},
			UserID:    "admin",
			UserKey:   "key",
		},
	}
}

func storedCephConnection(t *testing.T, cl client.Client, name string) *storagev1alpha1.CephClusterConnection {
	t.Helper()
	cc := &storagev1alpha1.CephClusterConnection{}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: name}, cc); err != nil {
		t.Fatal(err)
	}
	return cc
}

func reconcileCephConnectionAndPublish(t *testing.T, cl client.Client, name string) {
	t.Helper()
	ctx := context.Background()
	cc := storedCephConnection(t, cl, name)
	_, msg, _, err := reconcileCephClusterConnection(ctx, cl, cl, logger.NewNop(), cc, testSecretNamespace)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if err := updateCephClusterConnectionStatus(ctx, cl, nil, cc, nil, msg, passedProbe); err != nil {
		t.Fatalf("updating status: %v", err)
	}
}

func TestAddingTheConnectionFinalizerLeavesTheSpecAlone(t *testing.T) {
	writes := &specWrites{}
	cc := finalizerTestConnection()
	cl := generationTrackingClient(t, writes, cc)

	added, err := addFinalizerIfNotExists(context.Background(), cl, cc, CephClusterConnectionControllerFinalizerName)
	if err != nil || !added {
		t.Fatalf("addFinalizerIfNotExists = %t, %v", added, err)
	}

	got := storedCephConnection(t, cl, cc.Name)
	if !slices.Contains(got.Finalizers, CephClusterConnectionControllerFinalizerName) {
		t.Fatalf("finalizers = %v, want %s", got.Finalizers, CephClusterConnectionControllerFinalizerName)
	}
	if got.Generation != 1 {
		t.Errorf("generation = %d, want 1: adding a finalizer must not write the spec", got.Generation)
	}
	assertNoSpecWrites(t, writes)
}

func TestRemovingTheConnectionFinalizerLeavesTheSpecAlone(t *testing.T) {
	writes := &specWrites{}
	cc := finalizerTestConnection()
	cc.Finalizers = []string{"other", CephClusterConnectionControllerFinalizerName}
	cl := generationTrackingClient(t, writes, cc)

	if err := removeFinalizerIfExists(context.Background(), cl, cc, CephClusterConnectionControllerFinalizerName); err != nil {
		t.Fatalf("removeFinalizerIfExists: %v", err)
	}

	got := storedCephConnection(t, cl, cc.Name)
	if !slices.Equal(got.Finalizers, []string{"other"}) {
		t.Fatalf("finalizers = %v, want [other]", got.Finalizers)
	}
	if got.Generation != 1 {
		t.Errorf("generation = %d, want 1: removing a finalizer must not write the spec", got.Generation)
	}
	assertNoSpecWrites(t, writes)
}

func TestAddingTheClassFinalizerLeavesTheSpecAlone(t *testing.T) {
	writes := &specWrites{}
	cephSC := cephClassForConnectionTest()
	cephSC.Spec.CephFS = &storagev1alpha1.CephStorageClassCephFS{}
	cl := generationTrackingClient(t, writes, cephSC)

	added, err := addFinalizerIfNotExists(context.Background(), cl, cephSC, CephStorageClassControllerFinalizerName)
	if err != nil || !added {
		t.Fatalf("addFinalizerIfNotExists = %t, %v", added, err)
	}

	got := &storagev1alpha1.CephStorageClass{}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: cephSC.Name}, got); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Finalizers, CephStorageClassControllerFinalizerName) {
		t.Fatalf("finalizers = %v, want %s", got.Finalizers, CephStorageClassControllerFinalizerName)
	}
	if got.Generation != 1 {
		t.Errorf("generation = %d, want 1: adding a finalizer must not write the spec", got.Generation)
	}
	assertNoSpecWrites(t, writes)
}

func TestCephClusterConnectionUpdateWithANewGenerationIsReconciled(t *testing.T) {
	oldConn := finalizerTestConnection()
	newConn := oldConn.DeepCopy()
	newConn.Generation = 2

	if !shouldReconcileCephClusterConnectionUpdate(oldConn, newConn) {
		t.Error("an update that raised the generation must be reconciled even when the decoded spec is equal")
	}

	statusOnly := newConn.DeepCopy()
	statusOnly.Status = &storagev1alpha1.CephClusterConnectionStatus{ObservedGeneration: 2}
	if shouldReconcileCephClusterConnectionUpdate(newConn, statusOnly) {
		t.Error("a status-only update must not be reconciled")
	}

	finalizerOnly := newConn.DeepCopy()
	finalizerOnly.Finalizers = []string{CephClusterConnectionControllerFinalizerName}
	if shouldReconcileCephClusterConnectionUpdate(newConn, finalizerOnly) {
		t.Error("a finalizer-only update must not be reconciled")
	}

	changed := newConn.DeepCopy()
	changed.Spec.Monitors = []string{"mon2"}
	if !shouldReconcileCephClusterConnectionUpdate(newConn, changed) {
		t.Error("a spec change must be reconciled")
	}

	deleting := newConn.DeepCopy()
	deleting.DeletionTimestamp = &metav1.Time{}
	if !shouldReconcileCephClusterConnectionUpdate(newConn, deleting) {
		t.Error("an update of a connection being deleted must be reconciled")
	}
}

func TestCephStorageClassLeavesWaitingForDependencyAfterAConnectionWriteWithTheSameSpec(t *testing.T) {
	writes := &specWrites{}
	cc := finalizerTestConnection()
	cephSC := cephClassForConnectionTest()
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: internal.CSICephConfigMapName, Namespace: testSecretNamespace},
		Data:       map[string]string{"config.json": "[]"},
	}
	cl := generationTrackingClient(t, writes, cc, cephSC, configMap)

	reconcileCephConnectionAndPublish(t, cl, cc.Name)
	_, ready, _, reconcileErr := reconcileCephClassAndPublish(t, cl, cephSC)
	if reconcileErr != nil || ready == nil || ready.Status != metav1.ConditionTrue {
		t.Fatalf("before the write: Ready = %+v, err = %v, want True", ready, reconcileErr)
	}

	before := storedCephConnection(t, cl, cc.Name)
	if err := cl.Update(context.Background(), before.DeepCopy()); err != nil {
		t.Fatalf("writing the connection: %v", err)
	}
	after := storedCephConnection(t, cl, cc.Name)
	if after.Generation == before.Generation {
		t.Fatalf("generation = %d, the write must raise it", after.Generation)
	}

	if shouldReconcileCephClusterConnectionUpdate(before, after) {
		reconcileCephConnectionAndPublish(t, cl, cc.Name)
	}

	cephSC = &storagev1alpha1.CephStorageClass{}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: "sc-1"}, cephSC); err != nil {
		t.Fatal(err)
	}
	_, ready, _, reconcileErr = reconcileCephClassAndPublish(t, cl, cephSC)
	if reconcileErr != nil {
		t.Fatalf("reconcile: %v", reconcileErr)
	}
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != conditions.ReasonReconciled {
		t.Fatalf("Ready = %+v, want True/%s", ready, conditions.ReasonReconciled)
	}
}
