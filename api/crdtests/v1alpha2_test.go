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
	"path/filepath"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/deckhouse/csi-ceph/api/v1alpha2"
	"github.com/deckhouse/sds-common-lib/crdtest"
)

// v1alpha2Client talks to an apiserver that stores v1alpha2. There is no
// conversion webhook here: with v1alpha1 stored, the fields that differ would
// be pruned. The conversion is tested in images/controller/internal/conversion.
func v1alpha2Client(t *testing.T) client.Client {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"storage.deckhouse.io_cephclusterconnections.yaml", "storage.deckhouse.io_cephstorageclasses.yaml"} {
		raw, err := os.ReadFile(filepath.Join("../../crds", name))
		if err != nil {
			t.Fatal(err)
		}
		crd := map[string]any{}
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatal(err)
		}
		versions, _, err := unstructured.NestedSlice(crd, "spec", "versions")
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range versions {
			version := v.(map[string]any)
			if stored := version["name"] == "v1alpha1"; version["storage"] != stored {
				t.Fatalf("%s: %v has storage=%v", name, version["name"], version["storage"])
			}
			version["storage"] = version["name"] == "v1alpha2"
		}
		if err := unstructured.SetNestedSlice(crd, versions, "spec", "versions"); err != nil {
			t.Fatal(err)
		}
		if raw, err = yaml.Marshal(crd); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env, err := crdtest.Start(crdtest.Options{
		CRDPaths:    []string{dir},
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
		{name: "CephFS", base: cephFSClassV1alpha2, change: func(*class) {}},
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
