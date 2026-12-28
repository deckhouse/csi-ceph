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

package crdtests

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/deckhouse/csi-ceph/api/v1alpha2"
	"github.com/deckhouse/sds-common-lib/crdtest"
)

// v1alpha2Client talks to an apiserver with the CRDs as they are shipped. They
// store v1alpha2, so its requests need no conversion webhook. The conversion is
// tested in images/controller/internal/conversion.
func v1alpha2Client(t *testing.T) client.Client {
	t.Helper()
	env, err := crdtest.Start(crdtest.Options{
		CRDPaths:    []string{"../../crds"},
		AddToScheme: []func(*runtime.Scheme) error{v1alpha2.AddToScheme},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	return env.Client
}

// useShippedConversion sets spec.conversion of crds/, which envtest removes, and
// waits until it applies to the objects of the other version.
func useShippedConversion(t *testing.T, cl client.Client, old *unstructured.Unstructured) {
	t.Helper()
	const name = "cephstorageclasses.storage.deckhouse.io"
	raw, err := os.ReadFile("../../crds/storage.deckhouse.io_cephstorageclasses.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var shipped map[string]any
	if err := yaml.Unmarshal(raw, &shipped); err != nil {
		t.Fatal(err)
	}
	conversion, found, err := unstructured.NestedMap(shipped, "spec", "conversion")
	if err != nil || !found {
		t.Fatalf("%s has no spec.conversion: %v", name, err)
	}
	crd := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition"}}
	if err := cl.Get(t.Context(), client.ObjectKey{Name: name}, crd); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedMap(crd.Object, conversion, "spec", "conversion"); err != nil {
		t.Fatal(err)
	}
	if err := cl.Update(t.Context(), crd); err != nil {
		t.Fatal(err)
	}
	err = wait.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
		return cl.Create(ctx, old.DeepCopy(), client.DryRunAll) != nil, nil
	})
	if err != nil {
		t.Fatalf("waiting for the conversion: %v", err)
	}
}

func rbdClassV1alpha2() *v1alpha2.CephStorageClass {
	return &v1alpha2.CephStorageClass{Spec: v1alpha2.CephStorageClassSpec{
		StorageConnectionName: "ceph", ReclaimPolicy: "Delete", Type: v1alpha2.CephStorageClassTypeRBD, Pool: "rbd", FSType: "xfs",
	}}
}

func cephFSClassV1alpha2() *v1alpha2.CephStorageClass {
	return &v1alpha2.CephStorageClass{Spec: v1alpha2.CephStorageClassSpec{
		StorageConnectionName: "ceph", ReclaimPolicy: "Delete", Type: v1alpha2.CephStorageClassTypeCephFS,
		CephFS: &v1alpha2.CephStorageClassCephFS{FSName: "cephfs"},
	}}
}

func TestV1alpha2(t *testing.T) {
	cl := v1alpha2Client(t)
	ctx := context.Background()

	// v1alpha1 has fields that v1alpha2 would drop without conversion.
	t.Run("v1alpha1 is refused until the controller configures the webhook", func(t *testing.T) {
		old := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "storage.deckhouse.io/v1alpha1", "kind": "CephStorageClass",
			"metadata": map[string]any{"name": "too-early"},
			"spec": map[string]any{
				"clusterConnectionName": "ceph", "reclaimPolicy": "Delete", "type": "RBD", "rbd": map[string]any{"pool": "rbd"},
			},
		}}
		useShippedConversion(t, cl, old)
		if err := cl.Create(ctx, old); err == nil {
			t.Fatal("the class was stored without conversion")
		}
		if err := cl.Get(ctx, client.ObjectKey{Name: "too-early"}, &v1alpha2.CephStorageClass{}); !apierrors.IsNotFound(err) {
			t.Fatalf("get the refused class: %v", err)
		}
	})

	type class = v1alpha2.CephStorageClass
	for _, tt := range []struct {
		name    string
		base    func() *class
		change  func(*class)
		wantErr []string
	}{
		{name: "RBD", base: rbdClassV1alpha2, change: func(*class) {}},
		{name: "RBD without fsType", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.FSType = "" }},
		{name: "RBD with ext4", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.FSType = "ext4" }},
		{
			name: "RBD with an unknown file system", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.FSType = "ntfs" },
			wantErr: []string{"spec.fsType", "Unsupported value"},
		},
		{name: "RBD with an empty cephFS", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.CephFS = &v1alpha2.CephStorageClassCephFS{} }},
		{name: "RBD with dataPool", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.DataPool = "EC_Pool.Data-01" }},
		{name: "RBD with 253-byte dataPool", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.DataPool = strings.Repeat("a", 253) }},
		{
			name: "RBD with 254-byte dataPool", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.DataPool = strings.Repeat("a", 254) },
			wantErr: []string{"spec.dataPool", "253"},
		},
		{
			name: "RBD with dataPool equal to pool", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.DataPool = c.Spec.Pool },
			wantErr: []string{"spec.dataPool", "Field 'dataPool' must differ from 'pool'."},
		},
		{
			name: "RBD with cephFS.dataPool", base: rbdClassV1alpha2,
			change:  func(c *class) { c.Spec.CephFS = &v1alpha2.CephStorageClassCephFS{DataPool: "cephfs-data"} },
			wantErr: []string{"Field 'cephFS.dataPool' is forbidden for 'RBD' type."},
		},
		{name: "CephFS", base: cephFSClassV1alpha2, change: func(*class) {}},
		{name: "CephFS with cephFS.dataPool", base: cephFSClassV1alpha2, change: func(c *class) { c.Spec.CephFS.DataPool = "CephFS_EC.Pool-01" }},
		{name: "CephFS with 253-byte cephFS.dataPool", base: cephFSClassV1alpha2, change: func(c *class) { c.Spec.CephFS.DataPool = strings.Repeat("b", 253) }},
		{
			name: "CephFS with 254-byte cephFS.dataPool", base: cephFSClassV1alpha2, change: func(c *class) { c.Spec.CephFS.DataPool = strings.Repeat("b", 254) },
			wantErr: []string{"spec.cephFS.dataPool", "253"},
		},
		{
			name: "CephFS with dataPool", base: cephFSClassV1alpha2, change: func(c *class) { c.Spec.DataPool = "ec-data" },
			wantErr: []string{"Field 'dataPool' is forbidden for 'CephFS' type."},
		},
		{
			name: "RBD without pool", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.Pool = "" },
			wantErr: []string{"Field 'pool' is required for 'RBD' type."},
		},
		{
			name: "RBD with fsName", base: rbdClassV1alpha2,
			change:  func(c *class) { c.Spec.CephFS = &v1alpha2.CephStorageClassCephFS{FSName: "cephfs"} },
			wantErr: []string{"Field 'cephFS' is forbidden for 'RBD' type."},
		},
		{
			name: "CephFS without cephFS", base: cephFSClassV1alpha2, change: func(c *class) { c.Spec.CephFS = nil },
			wantErr: []string{"Field 'cephFS.fsName' is required for 'CephFS' type."},
		},
		{
			name: "CephFS without fsName", base: cephFSClassV1alpha2, change: func(c *class) { c.Spec.CephFS.FSName = "" },
			wantErr: []string{"Field 'cephFS.fsName' is required for 'CephFS' type."},
		},
		{
			name: "CephFS with pool", base: cephFSClassV1alpha2, change: func(c *class) { c.Spec.Pool = "rbd" },
			wantErr: []string{"Field 'pool' is forbidden for 'CephFS' type."},
		},
		{
			name: "CephFS with fsType", base: cephFSClassV1alpha2, change: func(c *class) { c.Spec.FSType = "ext4" },
			wantErr: []string{"Field 'fsType' is forbidden for 'CephFS' type."},
		},
		{
			name: "no connection", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.StorageConnectionName = "" },
			wantErr: []string{"Field 'storageConnectionName' is required."},
		},
		{
			name: "unknown type", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.Type = "NFS" },
			wantErr: []string{"Unsupported value"},
		},
		{
			name: "unknown reclaim policy", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.ReclaimPolicy = "Recycle" },
			wantErr: []string{"Unsupported value"},
		},
	} {
		t.Run("create class/"+tt.name, func(t *testing.T) {
			csc := tt.base()
			csc.Name = objectName("create", tt.name)
			tt.change(csc)
			expectAdmission(t, cl.Create(ctx, csc), tt.wantErr...)
		})
	}

	const connectionImmutable = "The connection is immutable: 'storageConnectionName' must keep its value."
	for _, tt := range []struct {
		name    string
		base    func() *class
		change  func(*class)
		wantErr []string
	}{
		{name: "connection", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.StorageConnectionName = "other" }, wantErr: []string{connectionImmutable}},
		{name: "connection removed", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.StorageConnectionName = "" }, wantErr: []string{connectionImmutable, "is required."}},
		{name: "pool", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.Pool = "other" }, wantErr: []string{"spec.pool", "Value is immutable."}},
		{name: "fsType", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.FSType = "ext4" }, wantErr: []string{"spec.fsType", "Value is immutable."}},
		{name: "fsType removed", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.FSType = "" }, wantErr: []string{"spec.fsType", "Value is immutable."}},
		{
			name: "the default fsType removed",
			base: func() *class {
				csc := rbdClassV1alpha2()
				csc.Spec.FSType = "ext4"
				return csc
			},
			change: func(c *class) { c.Spec.FSType = "" },
		},
		{name: "reclaimPolicy", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.ReclaimPolicy = "Retain" }, wantErr: []string{"spec.reclaimPolicy", "Value is immutable."}},
		{name: "fsName", base: cephFSClassV1alpha2, change: func(c *class) { c.Spec.CephFS.FSName = "other" }, wantErr: []string{"spec.cephFS.fsName", "Value is immutable."}},
		{
			name: "type", base: rbdClassV1alpha2,
			change: func(c *class) {
				c.Spec = cephFSClassV1alpha2().Spec
			},
			wantErr: []string{"spec.type", "Value is immutable."},
		},
		{name: "labels", base: rbdClassV1alpha2, change: func(c *class) { c.Labels = map[string]string{"a": "b"} }},
		{
			name: "labels on RBD with dataPool",
			base: func() *class {
				csc := rbdClassV1alpha2()
				csc.Spec.DataPool = "ec-data"
				return csc
			},
			change: func(c *class) { c.Labels = map[string]string{"a": "b"} },
		},
		{name: "labels on CephFS without dataPool", base: cephFSClassV1alpha2, change: func(c *class) { c.Labels = map[string]string{"a": "b"} }},
		{
			name: "labels on CephFS with dataPool",
			base: func() *class {
				csc := cephFSClassV1alpha2()
				csc.Spec.CephFS.DataPool = "cephfs-ec"
				return csc
			},
			change: func(c *class) { c.Labels = map[string]string{"a": "b"} },
		},
		{name: "dataPool added", base: rbdClassV1alpha2, change: func(c *class) { c.Spec.DataPool = "ec-data" }, wantErr: []string{"spec.dataPool", "Value is immutable."}},
		{
			name: "dataPool changed",
			base: func() *class {
				csc := rbdClassV1alpha2()
				csc.Spec.DataPool = "ec-data"
				return csc
			},
			change:  func(c *class) { c.Spec.DataPool = "ec-other" },
			wantErr: []string{"spec.dataPool", "Value is immutable."},
		},
		{
			name: "dataPool removed",
			base: func() *class {
				csc := rbdClassV1alpha2()
				csc.Spec.DataPool = "ec-data"
				return csc
			},
			change:  func(c *class) { c.Spec.DataPool = "" },
			wantErr: []string{"spec.dataPool", "Value is immutable."},
		},
		{name: "cephFS.dataPool added", base: cephFSClassV1alpha2, change: func(c *class) { c.Spec.CephFS.DataPool = "cephfs-ec" }, wantErr: []string{"spec.cephFS.dataPool", "Value is immutable."}},
		{
			name: "cephFS.dataPool changed",
			base: func() *class {
				csc := cephFSClassV1alpha2()
				csc.Spec.CephFS.DataPool = "cephfs-ec"
				return csc
			},
			change:  func(c *class) { c.Spec.CephFS.DataPool = "cephfs-other" },
			wantErr: []string{"spec.cephFS.dataPool", "Value is immutable."},
		},
		{
			name: "cephFS.dataPool removed",
			base: func() *class {
				csc := cephFSClassV1alpha2()
				csc.Spec.CephFS.DataPool = "cephfs-ec"
				return csc
			},
			change:  func(c *class) { c.Spec.CephFS.DataPool = "" },
			wantErr: []string{"spec.cephFS.dataPool", "Value is immutable."},
		},
	} {
		t.Run("update class/"+tt.name, func(t *testing.T) {
			csc := tt.base()
			csc.Name = objectName("update", tt.name)
			if err := cl.Create(ctx, csc); err != nil {
				t.Fatal(err)
			}
			tt.change(csc)
			expectAdmission(t, cl.Update(ctx, csc), tt.wantErr...)
		})
	}

	for _, tt := range []struct {
		name    string
		spec    map[string]any
		wantErr []string
	}{
		{
			name: "RBD with empty dataPool",
			spec: map[string]any{
				"storageConnectionName": "ceph",
				"reclaimPolicy":         "Delete",
				"type":                  v1alpha2.CephStorageClassTypeRBD,
				"pool":                  "rbd",
				"dataPool":              "",
			},
			wantErr: []string{"spec.dataPool", "at least 1"},
		},
		{
			name: "CephFS with empty cephFS.dataPool",
			spec: map[string]any{
				"storageConnectionName": "ceph",
				"reclaimPolicy":         "Delete",
				"type":                  v1alpha2.CephStorageClassTypeCephFS,
				"cephFS":                map[string]any{"fsName": "cephfs", "dataPool": ""},
			},
			wantErr: []string{"spec.cephFS.dataPool", "at least 1"},
		},
		{
			name: "RBD with empty cephFS fsName",
			spec: map[string]any{
				"storageConnectionName": "ceph",
				"reclaimPolicy":         "Delete",
				"type":                  v1alpha2.CephStorageClassTypeRBD,
				"pool":                  "rbd",
				"cephFS":                map[string]any{"fsName": ""},
			},
		},
	} {
		t.Run("raw create class/"+tt.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": v1alpha2.SchemeGroupVersion.String(),
					"kind":       "CephStorageClass",
					"metadata":   map[string]any{"name": objectName("raw-create", tt.name)},
					"spec":       tt.spec,
				},
			}
			expectAdmission(t, cl.Create(ctx, obj), tt.wantErr...)
		})
	}

	for _, tt := range []struct {
		name      string
		base      func() *class
		patchType types.PatchType
		patchBody string
		wantErr   []string
	}{
		{
			name: "merge patch null dataPool",
			base: func() *class {
				csc := rbdClassV1alpha2()
				csc.Spec.DataPool = "ec-data"
				return csc
			},
			patchType: types.MergePatchType,
			patchBody: `{"spec":{"dataPool":null}}`,
			wantErr:   []string{"spec.dataPool", "Value is immutable."},
		},
		{
			name: "json patch remove dataPool",
			base: func() *class {
				csc := rbdClassV1alpha2()
				csc.Spec.DataPool = "ec-data"
				return csc
			},
			patchType: types.JSONPatchType,
			patchBody: `[{"op":"remove","path":"/spec/dataPool"}]`,
			wantErr:   []string{"spec.dataPool", "Value is immutable."},
		},
		{
			name: "merge patch null cephFS.dataPool",
			base: func() *class {
				csc := cephFSClassV1alpha2()
				csc.Spec.CephFS.DataPool = "cephfs-ec"
				return csc
			},
			patchType: types.MergePatchType,
			patchBody: `{"spec":{"cephFS":{"dataPool":null}}}`,
			wantErr:   []string{"spec.cephFS.dataPool", "Value is immutable."},
		},
		{
			name: "json patch remove cephFS.dataPool",
			base: func() *class {
				csc := cephFSClassV1alpha2()
				csc.Spec.CephFS.DataPool = "cephfs-ec"
				return csc
			},
			patchType: types.JSONPatchType,
			patchBody: `[{"op":"remove","path":"/spec/cephFS/dataPool"}]`,
			wantErr:   []string{"spec.cephFS.dataPool", "Value is immutable."},
		},
	} {
		t.Run("patch class/"+tt.name, func(t *testing.T) {
			csc := tt.base()
			csc.Name = objectName("patch", tt.name)
			if err := cl.Create(ctx, csc); err != nil {
				t.Fatal(err)
			}
			patch := client.RawPatch(tt.patchType, []byte(tt.patchBody))
			expectAdmission(t, cl.Patch(ctx, csc.DeepCopy(), patch), tt.wantErr...)
		})
	}

	connection := func(name string) *v1alpha2.CephClusterConnection {
		return &v1alpha2.CephClusterConnection{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha2.CephClusterConnectionSpec{
				ClusterID: "id", Monitors: []string{"10.0.0.1:6789"}, UserID: "admin", UserKey: "user-key",
				CephFS: &v1alpha2.CephClusterConnectionSpecCephFS{SubvolumeGroup: "csi"},
			},
		}
	}
	t.Run("connection without userKey", func(t *testing.T) {
		ccc := connection("no-key")
		ccc.Spec.UserKey = ""
		expectAdmission(t, cl.Create(ctx, ccc), "spec.userKey")
	})
	const cephFSImmutable = "The spec.cephFS field is immutable (cannot be added, removed, or changed)."
	for _, tt := range []struct {
		name    string
		change  func(*v1alpha2.CephClusterConnection)
		wantErr []string
	}{
		{"clusterID", func(c *v1alpha2.CephClusterConnection) { c.Spec.ClusterID = "other" }, []string{"The clusterID field is immutable."}},
		{"cephFS removed", func(c *v1alpha2.CephClusterConnection) { c.Spec.CephFS = nil }, []string{cephFSImmutable}},
		{"subvolumeGroup", func(c *v1alpha2.CephClusterConnection) { c.Spec.CephFS.SubvolumeGroup = "other" }, []string{cephFSImmutable}},
		{"credentials and monitors", func(c *v1alpha2.CephClusterConnection) {
			c.Spec.UserID, c.Spec.UserKey, c.Spec.Monitors = "csi", "rotated", []string{"10.0.0.2:6789"}
		}, nil},
	} {
		t.Run("update connection/"+tt.name, func(t *testing.T) {
			ccc := connection(objectName("update", tt.name))
			if err := cl.Create(ctx, ccc); err != nil {
				t.Fatal(err)
			}
			tt.change(ccc)
			expectAdmission(t, cl.Update(ctx, ccc), tt.wantErr...)
		})
	}
}
