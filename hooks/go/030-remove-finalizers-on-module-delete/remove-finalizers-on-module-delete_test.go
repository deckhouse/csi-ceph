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
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/deckhouse/sds-common-lib/modulehooks"
)

// TestVendorFinalizersRemovedWithoutDroppingForeignOnes pins that module
// uninstall releases the finalizers every csi-ceph controller installs -
// including on CephStorageClass, CephClusterAuthentication and legacy
// VolumeSnapshotClasses, which CRGVKsForFinalizerRemoval did not cover
// before this test was added - while
// leaving any finalizer that belongs to something else untouched.
func TestVendorFinalizersRemovedWithoutDroppingForeignOnes(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, storagev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}

	foreign := "other.example/keep"
	unstructuredObj := func(g schema.GroupVersionKind, name, finalizer string) *unstructured.Unstructured {
		scheme.AddKnownTypeWithName(g, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(g.GroupVersion().WithKind(g.Kind+"List"), &unstructured.UnstructuredList{})
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(g)
		obj.SetName(name)
		obj.SetFinalizers([]string{finalizer, foreign})
		return obj
	}
	unstructuredCR := func(kind, name, finalizer string) *unstructured.Unstructured {
		return unstructuredObj(schema.GroupVersionKind{Group: "storage.deckhouse.io", Version: "v1alpha1", Kind: kind}, name, finalizer)
	}

	cephClusterConnection := unstructuredCR("CephClusterConnection", "connection", "storage.deckhouse.io/ceph-cluster-connection-controller")
	cephStorageClass := unstructuredCR("CephStorageClass", "class", "storage.deckhouse.io/ceph-storage-class-controller")
	cephClusterAuthentication := unstructuredCR("CephClusterAuthentication", "auth", "storage.deckhouse.io/ceph-cluster-authentication-controller")
	volumeSnapshotClass := unstructuredObj(schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotClass"}, "class", "storage.deckhouse.io/ceph-storage-class-controller")

	sc := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "class", Finalizers: []string{"storage.deckhouse.io/ceph-storage-class-controller", foreign}},
		Provisioner: "rbd.csi.ceph.com",
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "d8-csi-ceph", Finalizers: []string{"storage.deckhouse.io/ceph-cluster-connection-controller", foreign}}}
	configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config", Namespace: "d8-csi-ceph", Finalizers: []string{"storage.deckhouse.io/ceph-cluster-connection-controller", foreign}}}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		secret, configMap, sc, cephClusterConnection, cephStorageClass, cephClusterAuthentication, volumeSnapshotClass,
	).Build()

	if err := modulehooks.RemoveOnDelete(ctx, cl, cleanupOptions()); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		obj  client.Object
		key  client.ObjectKey
	}{
		{"Secret", &corev1.Secret{}, client.ObjectKey{Namespace: "d8-csi-ceph", Name: "secret"}},
		{"ConfigMap", &corev1.ConfigMap{}, client.ObjectKey{Namespace: "d8-csi-ceph", Name: "config"}},
		{"StorageClass", &storagev1.StorageClass{}, client.ObjectKey{Name: "class"}},
		{"CephClusterConnection", cephClusterConnection.DeepCopy(), client.ObjectKey{Name: "connection"}},
		{"CephStorageClass", cephStorageClass.DeepCopy(), client.ObjectKey{Name: "class"}},
		{"CephClusterAuthentication", cephClusterAuthentication.DeepCopy(), client.ObjectKey{Name: "auth"}},
		{"VolumeSnapshotClass", volumeSnapshotClass.DeepCopy(), client.ObjectKey{Name: "class"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := cl.Get(ctx, tc.key, tc.obj); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(tc.obj.GetFinalizers(), []string{foreign}) {
				t.Errorf("finalizers = %v, want only %q kept", tc.obj.GetFinalizers(), foreign)
			}
		})
	}
}
