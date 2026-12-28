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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/sds-common-lib/capacity"
)

const (
	connectionRequiredRule  = "Field 'storageConnectionName' is required."
	connectionSynonymRule   = "Set the connection either in 'storageConnectionName' or in 'clusterConnectionName', not in both."
	connectionImmutableRule = "The connection is immutable: 'storageConnectionName' or 'clusterConnectionName' must keep its value."
)

func storageConnectionClass(name string) *v1alpha1.CephStorageClass {
	csc := rbdClass(name)
	csc.Spec.ClusterConnectionName = ""
	csc.Spec.StorageConnectionName = "ceph"
	return csc
}

func rbdClass(name string) *v1alpha1.CephStorageClass {
	return &v1alpha1.CephStorageClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.CephStorageClassSpec{
			ClusterConnectionName: "ceph",
			ReclaimPolicy:         "Delete",
			Type:                  v1alpha1.CephStorageClassTypeRBD,
			RBD:                   &v1alpha1.CephStorageClassRBD{Pool: "rbd", DefaultFSType: "ext4"},
		},
	}
}

func cephFSClass(name string) *v1alpha1.CephStorageClass {
	return &v1alpha1.CephStorageClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.CephStorageClassSpec{
			ClusterConnectionName: "ceph",
			ReclaimPolicy:         "Delete",
			Type:                  v1alpha1.CephStorageClassTypeCephFS,
			CephFS:                &v1alpha1.CephStorageClassCephFS{FSName: "cephfs"},
		},
	}
}

func createClass(t *testing.T, csc *v1alpha1.CephStorageClass) {
	t.Helper()
	if err := k8sClient.Create(context.Background(), csc); err != nil {
		t.Fatalf("create CephStorageClass %s: %v", csc.Name, err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), csc) })
}

func TestCephStorageClassCreate(t *testing.T) {
	for _, tt := range []struct {
		name    string
		csc     func(name string) *v1alpha1.CephStorageClass
		wantErr []string
	}{
		{name: "RBD", csc: rbdClass},
		{name: "CephFS", csc: cephFSClass},
		{
			name: "CephFS without fsName",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.CephFS = nil
				return csc
			},
			wantErr: []string{"Field 'cephFS.fsName' is required for 'CephFS' type."},
		},
		{
			name: "CephFS with an empty fsName",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.CephFS.FSName = ""
				return csc
			},
			wantErr: []string{"Field 'cephFS.fsName' is required for 'CephFS' type."},
		},
		{
			name: "CephFS with an RBD pool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.RBD = &v1alpha1.CephStorageClassRBD{Pool: "rbd"}
				return csc
			},
			wantErr: []string{"Field 'rbd' is forbidden for 'CephFS' type."},
		},
		{
			name: "RBD without rbd",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD = nil
				return csc
			},
			wantErr: []string{"Field 'rbd.pool' is required for 'RBD' type."},
		},
		{
			name: "RBD with an empty pool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD.Pool = ""
				return csc
			},
			wantErr: []string{"Field 'rbd.pool' is required for 'RBD' type."},
		},
		{
			name: "RBD with a CephFS fsName",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.CephFS = &v1alpha1.CephStorageClassCephFS{FSName: "cephfs"}
				return csc
			},
			wantErr: []string{"Field 'cephFS' is forbidden for 'RBD' type."},
		},
		{
			name: "RBD with xfs",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD.DefaultFSType = "xfs"
				return csc
			},
		},
		{
			name: "RBD with dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD.DataPool = "EC_Pool.Data-01"
				return csc
			},
		},
		{
			name: "RBD with 253-byte dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD.DataPool = strings.Repeat("a", 253)
				return csc
			},
		},
		{
			name: "RBD with 254-byte dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD.DataPool = strings.Repeat("a", 254)
				return csc
			},
			wantErr: []string{"spec.rbd.dataPool", "253"},
		},
		{
			name: "RBD with dataPool equal to pool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD.DataPool = csc.Spec.RBD.Pool
				return csc
			},
			wantErr: []string{"spec.rbd.dataPool", "Field 'rbd.dataPool' must differ from 'rbd.pool'."},
		},
		{
			name: "RBD with an empty cephFS",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.CephFS = &v1alpha1.CephStorageClassCephFS{}
				return csc
			},
		},
		{
			name: "RBD with a CephFS dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.CephFS = &v1alpha1.CephStorageClassCephFS{DataPool: "cephfs-data"}
				return csc
			},
			wantErr: []string{"Field 'cephFS.dataPool' is forbidden for 'RBD' type."},
		},
		{
			name: "CephFS with dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.CephFS.DataPool = "CephFS_EC.Pool-01"
				return csc
			},
		},
		{
			name: "CephFS with 253-byte dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.CephFS.DataPool = strings.Repeat("b", 253)
				return csc
			},
		},
		{
			name: "CephFS with 254-byte dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.CephFS.DataPool = strings.Repeat("b", 254)
				return csc
			},
			wantErr: []string{"spec.cephFS.dataPool", "253"},
		},
		{
			name: "CephFS with an empty rbd",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.RBD = &v1alpha1.CephStorageClassRBD{}
				return csc
			},
		},
		{
			name: "CephFS with rbd.defaultFSType only",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.RBD = &v1alpha1.CephStorageClassRBD{DefaultFSType: "ext4"}
				return csc
			},
		},
		{
			name: "CephFS with an RBD dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.RBD = &v1alpha1.CephStorageClassRBD{DataPool: "ec-data"}
				return csc
			},
			wantErr: []string{"Field 'rbd.dataPool' is forbidden for 'CephFS' type."},
		},
		{
			name: "RBD with an unknown file system",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD.DefaultFSType = "ntfs"
				return csc
			},
			wantErr: []string{"spec.rbd.defaultFSType", "Unsupported value"},
		},
		{
			name: "unknown type",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.Type = "NFS"
				return csc
			},
			wantErr: []string{"Unsupported value"},
		},
		{
			name: "unknown reclaim policy",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.ReclaimPolicy = "Recycle"
				return csc
			},
			wantErr: []string{"Unsupported value"},
		},
		{
			name: "without a connection",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.ClusterConnectionName = ""
				return csc
			},
			wantErr: []string{connectionRequiredRule},
		},
		{
			name: "storageConnectionName",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.ClusterConnectionName = ""
				csc.Spec.StorageConnectionName = "ceph"
				return csc
			},
		},
		{
			name: "connection in both fields",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.StorageConnectionName = "ceph"
				return csc
			},
			wantErr: []string{connectionSynonymRule},
		},
		{
			name: "connection in both fields with different values",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.StorageConnectionName = "other"
				return csc
			},
			wantErr: []string{connectionSynonymRule},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			csc := tt.csc(objectName("create", tt.name))
			err := k8sClient.Create(context.Background(), csc)
			if err == nil {
				t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), csc) })
			}
			expectAdmission(t, err, tt.wantErr...)
		})
	}
}

func TestCephStorageClassUpdate(t *testing.T) {
	for _, tt := range []struct {
		name    string
		csc     func(name string) *v1alpha1.CephStorageClass
		change  func(*v1alpha1.CephStorageClass)
		wantErr []string
	}{
		{
			name: "type",
			csc:  rbdClass,
			change: func(c *v1alpha1.CephStorageClass) {
				c.Spec.Type = v1alpha1.CephStorageClassTypeCephFS
				c.Spec.RBD = nil
				c.Spec.CephFS = &v1alpha1.CephStorageClassCephFS{FSName: "cephfs"}
			},
			wantErr: []string{"spec.type", "Value is immutable."},
		},
		{
			name:    "reclaimPolicy",
			csc:     rbdClass,
			change:  func(c *v1alpha1.CephStorageClass) { c.Spec.ReclaimPolicy = "Retain" },
			wantErr: []string{"spec.reclaimPolicy", "Value is immutable."},
		},
		{
			name:    "clusterConnectionName",
			csc:     rbdClass,
			change:  func(c *v1alpha1.CephStorageClass) { c.Spec.ClusterConnectionName = "other" },
			wantErr: []string{connectionImmutableRule},
		},
		{
			name: "storageConnectionName",
			csc:  storageConnectionClass,
			change: func(c *v1alpha1.CephStorageClass) {
				c.Spec.StorageConnectionName = "other"
			},
			wantErr: []string{connectionImmutableRule},
		},
		{
			name: "clusterConnectionName moves to storageConnectionName",
			csc:  rbdClass,
			change: func(c *v1alpha1.CephStorageClass) {
				c.Spec.ClusterConnectionName = ""
				c.Spec.StorageConnectionName = "ceph"
			},
		},
		{
			name: "storageConnectionName moves back to clusterConnectionName",
			csc:  storageConnectionClass,
			change: func(c *v1alpha1.CephStorageClass) {
				c.Spec.StorageConnectionName = ""
				c.Spec.ClusterConnectionName = "ceph"
			},
		},
		{
			name: "clusterConnectionName moves to storageConnectionName of another connection",
			csc:  rbdClass,
			change: func(c *v1alpha1.CephStorageClass) {
				c.Spec.ClusterConnectionName = ""
				c.Spec.StorageConnectionName = "other"
			},
			wantErr: []string{connectionImmutableRule},
		},
		{
			name: "storageConnectionName added next to clusterConnectionName",
			csc:  rbdClass,
			change: func(c *v1alpha1.CephStorageClass) {
				c.Spec.StorageConnectionName = "ceph"
			},
			wantErr: []string{connectionSynonymRule},
		},
		{
			name: "connection removed",
			csc:  rbdClass,
			change: func(c *v1alpha1.CephStorageClass) {
				c.Spec.ClusterConnectionName = ""
			},
			wantErr: []string{connectionRequiredRule},
		},
		{
			name:    "rbd.pool",
			csc:     rbdClass,
			change:  func(c *v1alpha1.CephStorageClass) { c.Spec.RBD.Pool = "other" },
			wantErr: []string{"spec.rbd.pool", "Value is immutable."},
		},
		{
			name:    "rbd.defaultFSType",
			csc:     rbdClass,
			change:  func(c *v1alpha1.CephStorageClass) { c.Spec.RBD.DefaultFSType = "xfs" },
			wantErr: []string{"spec.rbd.defaultFSType", "Value is immutable."},
		},
		{
			name: "rbd.defaultFSType set once when empty",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD.DefaultFSType = ""
				return csc
			},
			change: func(c *v1alpha1.CephStorageClass) { c.Spec.RBD.DefaultFSType = "xfs" },
		},
		{
			name:    "cephFS.fsName",
			csc:     cephFSClass,
			change:  func(c *v1alpha1.CephStorageClass) { c.Spec.CephFS.FSName = "other" },
			wantErr: []string{"spec.cephFS.fsName", "Value is immutable."},
		},
		{
			name:   "clusterAuthenticationName is mutable",
			csc:    rbdClass,
			change: func(c *v1alpha1.CephStorageClass) { c.Spec.ClusterAuthenticationName = "auth" },
		},
		{
			name:    "rbd.dataPool added",
			csc:     rbdClass,
			change:  func(c *v1alpha1.CephStorageClass) { c.Spec.RBD.DataPool = "ec-data" },
			wantErr: []string{"spec.rbd.dataPool", "Value is immutable."},
		},
		{
			name: "rbd.dataPool changed",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD.DataPool = "ec-data"
				return csc
			},
			change:  func(c *v1alpha1.CephStorageClass) { c.Spec.RBD.DataPool = "ec-other" },
			wantErr: []string{"spec.rbd.dataPool", "Value is immutable."},
		},
		{
			name: "rbd.dataPool removed",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD.DataPool = "ec-data"
				return csc
			},
			change:  func(c *v1alpha1.CephStorageClass) { c.Spec.RBD.DataPool = "" },
			wantErr: []string{"spec.rbd.dataPool", "Value is immutable."},
		},
		{
			name:    "cephFS.dataPool added",
			csc:     cephFSClass,
			change:  func(c *v1alpha1.CephStorageClass) { c.Spec.CephFS.DataPool = "cephfs-ec" },
			wantErr: []string{"spec.cephFS.dataPool", "Value is immutable."},
		},
		{
			name: "cephFS.dataPool changed",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.CephFS.DataPool = "cephfs-ec"
				return csc
			},
			change:  func(c *v1alpha1.CephStorageClass) { c.Spec.CephFS.DataPool = "cephfs-other" },
			wantErr: []string{"spec.cephFS.dataPool", "Value is immutable."},
		},
		{
			name: "cephFS.dataPool removed",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.CephFS.DataPool = "cephfs-ec"
				return csc
			},
			change:  func(c *v1alpha1.CephStorageClass) { c.Spec.CephFS.DataPool = "" },
			wantErr: []string{"spec.cephFS.dataPool", "Value is immutable."},
		},
		{
			name:   "labels on RBD without dataPool",
			csc:    rbdClass,
			change: func(c *v1alpha1.CephStorageClass) { c.Labels = map[string]string{"env": "test"} },
		},
		{
			name: "labels on RBD with dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD.DataPool = "ec-data"
				return csc
			},
			change: func(c *v1alpha1.CephStorageClass) { c.Labels = map[string]string{"env": "test"} },
		},
		{
			name:   "labels on CephFS without dataPool",
			csc:    cephFSClass,
			change: func(c *v1alpha1.CephStorageClass) { c.Labels = map[string]string{"env": "test"} },
		},
		{
			name: "labels on CephFS with dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.CephFS.DataPool = "cephfs-ec"
				return csc
			},
			change: func(c *v1alpha1.CephStorageClass) { c.Labels = map[string]string{"env": "test"} },
		},
		{
			name: "connection moves on RBD with dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD.DataPool = "ec-data"
				return csc
			},
			change: func(c *v1alpha1.CephStorageClass) {
				c.Spec.ClusterConnectionName = ""
				c.Spec.StorageConnectionName = "ceph"
			},
		},
		{
			name: "connection moves on CephFS with dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.CephFS.DataPool = "cephfs-ec"
				return csc
			},
			change: func(c *v1alpha1.CephStorageClass) {
				c.Spec.ClusterConnectionName = ""
				c.Spec.StorageConnectionName = "ceph"
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			csc := tt.csc(objectName("update", tt.name))
			createClass(t, csc)
			tt.change(csc)
			expectAdmission(t, k8sClient.Update(context.Background(), csc), tt.wantErr...)
		})
	}
}

func TestCephStorageClassRawDataPools(t *testing.T) {
	ctx := context.Background()

	for _, tt := range []struct {
		name    string
		spec    map[string]any
		wantErr []string
	}{
		{
			name: "RBD with empty rbd.dataPool",
			spec: map[string]any{
				"storageConnectionName": "ceph",
				"reclaimPolicy":         "Delete",
				"type":                  v1alpha1.CephStorageClassTypeRBD,
				"rbd":                   map[string]any{"pool": "rbd", "dataPool": ""},
			},
			wantErr: []string{"spec.rbd.dataPool", "at least 1"},
		},
		{
			name: "CephFS with empty cephFS.dataPool",
			spec: map[string]any{
				"storageConnectionName": "ceph",
				"reclaimPolicy":         "Delete",
				"type":                  v1alpha1.CephStorageClassTypeCephFS,
				"cephFS":                map[string]any{"fsName": "cephfs", "dataPool": ""},
			},
			wantErr: []string{"spec.cephFS.dataPool", "at least 1"},
		},
		{
			name: "RBD with empty cephFS fsName",
			spec: map[string]any{
				"storageConnectionName": "ceph",
				"reclaimPolicy":         "Delete",
				"type":                  v1alpha1.CephStorageClassTypeRBD,
				"rbd":                   map[string]any{"pool": "rbd"},
				"cephFS":                map[string]any{"fsName": ""},
			},
		},
	} {
		t.Run("create/"+tt.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": v1alpha1.SchemeGroupVersion.String(),
					"kind":       "CephStorageClass",
					"metadata":   map[string]any{"name": objectName("raw-create", tt.name)},
					"spec":       tt.spec,
				},
			}
			err := k8sClient.Create(ctx, obj)
			if err == nil {
				t.Cleanup(func() { _ = k8sClient.Delete(ctx, obj) })
			}
			expectAdmission(t, err, tt.wantErr...)
		})
	}

	for _, tt := range []struct {
		name      string
		csc       func(name string) *v1alpha1.CephStorageClass
		patchType types.PatchType
		patchBody string
		wantErr   []string
	}{
		{
			name: "merge patch null rbd.dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD.DataPool = "ec-data"
				return csc
			},
			patchType: types.MergePatchType,
			patchBody: `{"spec":{"rbd":{"dataPool":null}}}`,
			wantErr:   []string{"spec.rbd.dataPool", "Value is immutable."},
		},
		{
			name: "json patch remove rbd.dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := rbdClass(name)
				csc.Spec.RBD.DataPool = "ec-data"
				return csc
			},
			patchType: types.JSONPatchType,
			patchBody: `[{"op":"remove","path":"/spec/rbd/dataPool"}]`,
			wantErr:   []string{"spec.rbd.dataPool", "Value is immutable."},
		},
		{
			name: "merge patch null cephFS.dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.CephFS.DataPool = "cephfs-ec"
				return csc
			},
			patchType: types.MergePatchType,
			patchBody: `{"spec":{"cephFS":{"dataPool":null}}}`,
			wantErr:   []string{"spec.cephFS.dataPool", "Value is immutable."},
		},
		{
			name: "json patch remove cephFS.dataPool",
			csc: func(name string) *v1alpha1.CephStorageClass {
				csc := cephFSClass(name)
				csc.Spec.CephFS.DataPool = "cephfs-ec"
				return csc
			},
			patchType: types.JSONPatchType,
			patchBody: `[{"op":"remove","path":"/spec/cephFS/dataPool"}]`,
			wantErr:   []string{"spec.cephFS.dataPool", "Value is immutable."},
		},
	} {
		t.Run("patch/"+tt.name, func(t *testing.T) {
			csc := tt.csc(objectName("raw-patch", tt.name))
			createClass(t, csc)
			patch := client.RawPatch(tt.patchType, []byte(tt.patchBody))
			expectAdmission(t, k8sClient.Patch(ctx, csc.DeepCopy(), patch), tt.wantErr...)
		})
	}
}

func TestCephStorageClassStatusCapacity(t *testing.T) {
	ctx := context.Background()
	csc := rbdClass("status-capacity")
	createClass(t, csc)

	at := metav1.NewTime(time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC))
	quota := resource.MustParse("50Gi")
	freeByQuota := resource.MustParse("40Gi")
	csc.Status = &v1alpha1.CephStorageClassStatus{Capacity: &v1alpha1.CephStorageClassCapacity{
		Capacity: capacity.Capacity{
			Size:        resource.MustParse("100Gi"),
			Used:        resource.MustParse("10Gi"),
			FreeOnDisk:  resource.MustParse("90Gi"),
			Quota:       &quota,
			FreeByQuota: &freeByQuota,
			UpdatedAt:   at,
		},
		Pool:          "rbd",
		ImagesInTrash: 2,
	}}
	if err := k8sClient.Status().Update(ctx, csc); err != nil {
		t.Fatalf("update the status with capacity: %v", err)
	}

	got := &v1alpha1.CephStorageClass{}
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(csc), got); err != nil {
		t.Fatal(err)
	}
	c := got.Status.Capacity
	if c == nil || c.Pool != "rbd" || c.FreeOnDisk.Cmp(resource.MustParse("90Gi")) != 0 || c.FreeByQuota == nil || c.FreeByQuota.Cmp(freeByQuota) != 0 || c.ImagesInTrash != 2 || !c.UpdatedAt.Equal(&at) {
		t.Fatalf("capacity read back as %+v", c)
	}

	for name, capacity := range map[string]string{
		"without pool":       `{"pool":null}`,
		"without freeOnDisk": `{"freeOnDisk":null}`,
		"without updatedAt":  `{"updatedAt":null}`,
		"not a quantity":     `{"freeOnDisk":"lots"}`,
	} {
		t.Run(name, func(t *testing.T) {
			patch := client.RawPatch(types.MergePatchType, []byte(`{"status":{"capacity":`+capacity+`}}`))
			err := k8sClient.Status().Patch(ctx, got.DeepCopy(), patch)
			if !apierrors.IsInvalid(err) {
				t.Fatalf("status patch %s: %v; want Invalid", capacity, err)
			}
		})
	}
}

func TestCephStorageClassConnectionColumn(t *testing.T) {
	former := rbdClass("column-former-field")
	former.Spec.ClusterConnectionName = "former"
	createClass(t, former)
	current := storageConnectionClass("column-current-field")
	current.Spec.StorageConnectionName = "current"
	createClass(t, current)

	for name, want := range map[string]string{former.Name: "former", current.Name: "current"} {
		t.Run(name, func(t *testing.T) {
			if got := tableCell(t, name, "Connection"); got != want {
				t.Fatalf("the Connection column of %s is %q, want %q", name, got, want)
			}
		})
	}
}

func tableCell(t *testing.T, name, column string) string {
	t.Helper()
	httpClient, err := rest.HTTPClientFor(restConfig)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodGet, strings.TrimSuffix(restConfig.Host, "/")+"/apis/storage.deckhouse.io/v1alpha1/cephstorageclasses/"+name, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "application/json;as=Table;v=v1;g=meta.k8s.io")
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET the table of %s: %s: %s", name, resp.Status, body)
	}

	var table metav1.Table
	if err := json.Unmarshal(body, &table); err != nil {
		t.Fatal(err)
	}
	if len(table.Rows) != 1 {
		t.Fatalf("the table of %s has %d rows", name, len(table.Rows))
	}
	for i, def := range table.ColumnDefinitions {
		if def.Name == column {
			return fmt.Sprint(table.Rows[0].Cells[i])
		}
	}
	t.Fatalf("the table of %s has no %s column", name, column)
	return ""
}
