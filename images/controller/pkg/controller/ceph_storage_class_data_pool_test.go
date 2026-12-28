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
	"maps"
	"strings"
	"testing"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	v1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	storagev1alpha1 "github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/config"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/internal"
	"github.com/deckhouse/sds-common-lib/logger"
)

// TestGetStoragecClassParamsDataPool verifies conditional propagation of
// rbd.dataPool and cephFS.dataPool into StorageClass parameters and ensures
// neither pool leaks across storage class types.
func TestGetStoragecClassParamsDataPool(t *testing.T) {
	t.Setenv(config.MsCrcDataEnvName, "")

	cases := []struct {
		name         string
		spec         storagev1alpha1.CephStorageClassSpec
		wantPool     string
		wantPoolKey  bool
		wantDataPool string
		wantDataKey  bool
		wantFSName   string
		wantFSKey    bool
	}{
		{
			name: "rbd_without_data_pool",
			spec: storagev1alpha1.CephStorageClassSpec{
				StorageConnectionName: "cc-1",
				ReclaimPolicy:         "Delete",
				Type:                  storagev1alpha1.CephStorageClassTypeRBD,
				RBD: &storagev1alpha1.CephStorageClassRBD{
					DefaultFSType: "ext4",
					Pool:          "rbd-meta",
				},
			},
			wantPool:    "rbd-meta",
			wantPoolKey: true,
			wantDataKey: false,
			wantFSKey:   false,
		},
		{
			name: "rbd_with_data_pool",
			spec: storagev1alpha1.CephStorageClassSpec{
				StorageConnectionName: "cc-1",
				ReclaimPolicy:         "Delete",
				Type:                  storagev1alpha1.CephStorageClassTypeRBD,
				RBD: &storagev1alpha1.CephStorageClassRBD{
					DefaultFSType: "ext4",
					Pool:          "rbd-meta",
					DataPool:      "rbd-ec-data",
				},
			},
			wantPool:     "rbd-meta",
			wantPoolKey:  true,
			wantDataPool: "rbd-ec-data",
			wantDataKey:  true,
			wantFSKey:    false,
		},
		{
			name: "cephfs_without_data_pool",
			spec: storagev1alpha1.CephStorageClassSpec{
				StorageConnectionName: "cc-1",
				ReclaimPolicy:         "Delete",
				Type:                  storagev1alpha1.CephStorageClassTypeCephFS,
				CephFS: &storagev1alpha1.CephStorageClassCephFS{
					FSName: "myfs",
				},
			},
			wantPoolKey: false,
			wantDataKey: false,
			wantFSName:  "myfs",
			wantFSKey:   true,
		},
		{
			name: "cephfs_with_data_pool",
			spec: storagev1alpha1.CephStorageClassSpec{
				StorageConnectionName: "cc-1",
				ReclaimPolicy:         "Delete",
				Type:                  storagev1alpha1.CephStorageClassTypeCephFS,
				CephFS: &storagev1alpha1.CephStorageClassCephFS{
					FSName:   "myfs",
					DataPool: "cephfs-ec-data",
				},
			},
			wantPool:    "cephfs-ec-data",
			wantPoolKey: true,
			wantDataKey: false,
			wantFSName:  "myfs",
			wantFSKey:   true,
		},
		{
			name: "rbd_does_not_leak_cephfs_data_pool",
			spec: storagev1alpha1.CephStorageClassSpec{
				StorageConnectionName: "cc-1",
				ReclaimPolicy:         "Delete",
				Type:                  storagev1alpha1.CephStorageClassTypeRBD,
				RBD: &storagev1alpha1.CephStorageClassRBD{
					DefaultFSType: "ext4",
					Pool:          "rbd-meta",
				},
				CephFS: &storagev1alpha1.CephStorageClassCephFS{
					FSName:   "leaked-fs",
					DataPool: "leaked-fs-pool",
				},
			},
			wantPool:    "rbd-meta",
			wantPoolKey: true,
			wantDataKey: false,
			wantFSKey:   false,
		},
		{
			name: "cephfs_without_data_pool_does_not_leak_rbd_pools",
			spec: storagev1alpha1.CephStorageClassSpec{
				StorageConnectionName: "cc-1",
				ReclaimPolicy:         "Delete",
				Type:                  storagev1alpha1.CephStorageClassTypeCephFS,
				CephFS: &storagev1alpha1.CephStorageClassCephFS{
					FSName: "myfs",
				},
				RBD: &storagev1alpha1.CephStorageClassRBD{
					DefaultFSType: "ext4",
					Pool:          "leaked-rbd-pool",
					DataPool:      "leaked-rbd-data",
				},
			},
			wantPoolKey: false,
			wantDataKey: false,
			wantFSName:  "myfs",
			wantFSKey:   true,
		},
		{
			name: "cephfs_with_data_pool_does_not_leak_rbd_pools",
			spec: storagev1alpha1.CephStorageClassSpec{
				StorageConnectionName: "cc-1",
				ReclaimPolicy:         "Delete",
				Type:                  storagev1alpha1.CephStorageClassTypeCephFS,
				CephFS: &storagev1alpha1.CephStorageClassCephFS{
					FSName:   "myfs",
					DataPool: "cephfs-ec-data",
				},
				RBD: &storagev1alpha1.CephStorageClassRBD{
					DefaultFSType: "ext4",
					Pool:          "leaked-rbd-pool",
					DataPool:      "leaked-rbd-data",
				},
			},
			wantPool:    "cephfs-ec-data",
			wantPoolKey: true,
			wantDataKey: false,
			wantFSName:  "myfs",
			wantFSKey:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cephSC := &storagev1alpha1.CephStorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sc"},
				Spec:       tc.spec,
			}

			params, err := GetStoragecClassParams(cephSC, "d8-csi-ceph", "cluster-1")
			if err != nil {
				t.Fatalf("GetStoragecClassParams: %v", err)
			}

			gotPool, hasPool := params["pool"]
			if hasPool != tc.wantPoolKey || gotPool != tc.wantPool {
				t.Errorf("params[\"pool\"] = %q (present=%t), want %q (present=%t)", gotPool, hasPool, tc.wantPool, tc.wantPoolKey)
			}

			gotDataPool, hasDataPool := params["dataPool"]
			if hasDataPool != tc.wantDataKey || gotDataPool != tc.wantDataPool {
				t.Errorf("params[\"dataPool\"] = %q (present=%t), want %q (present=%t)", gotDataPool, hasDataPool, tc.wantDataPool, tc.wantDataKey)
			}

			gotFSName, hasFSName := params["fsName"]
			if hasFSName != tc.wantFSKey || gotFSName != tc.wantFSName {
				t.Errorf("params[\"fsName\"] = %q (present=%t), want %q (present=%t)", gotFSName, hasFSName, tc.wantFSName, tc.wantFSKey)
			}
		})
	}
}

// TestValidateCephStorageClassSpecDataPool verifies defense-in-depth validation
// for rbd.dataPool == rbd.pool and nil spec.rbd without panicking, both directly
// and through RunStorageClassEventReconcile before any StorageClass is created.
func TestValidateCephStorageClassSpecDataPool(t *testing.T) {
	t.Run("rbd_data_pool_equals_pool_rejected", func(t *testing.T) {
		cephSC := &storagev1alpha1.CephStorageClass{
			ObjectMeta: metav1.ObjectMeta{Name: "rbd-same-pool"},
			Spec: storagev1alpha1.CephStorageClassSpec{
				StorageConnectionName: "cc-1",
				ReclaimPolicy:         "Delete",
				Type:                  storagev1alpha1.CephStorageClassTypeRBD,
				RBD: &storagev1alpha1.CephStorageClassRBD{
					DefaultFSType: "ext4",
					Pool:          "rbd-pool",
					DataPool:      "rbd-pool",
				},
			},
		}

		valid, msg := validateCephStorageClassSpec(cephSC)
		if valid {
			t.Fatal("validateCephStorageClassSpec = true, want false when rbd.dataPool == rbd.pool")
		}
		if !strings.Contains(msg, "spec.rbd.dataPool") || !strings.Contains(msg, "spec.rbd.pool") {
			t.Errorf("validation message = %q, want it to reference spec.rbd.dataPool and spec.rbd.pool", msg)
		}

		ctx := context.Background()
		cc := readyCephConnection()
		cl := newCephEngineTestClient(t, cephSC, cc)

		shouldRequeue, reconcileMsg, err := RunStorageClassEventReconcile(ctx, cl, cl, logger.NewNop(), cephSC, "d8-csi-ceph", nil)
		if err == nil {
			t.Fatal("RunStorageClassEventReconcile succeeded, want validation error")
		}
		if shouldRequeue {
			t.Error("shouldRequeue = true, want false for invalid spec")
		}
		if !strings.Contains(reconcileMsg, "spec.rbd.dataPool") {
			t.Errorf("reconcile message = %q, want it to reference spec.rbd.dataPool", reconcileMsg)
		}

		sc := &v1.StorageClass{}
		if getErr := cl.Get(ctx, client.ObjectKey{Name: cephSC.Name}, sc); !apierrors.IsNotFound(getErr) {
			t.Fatalf("StorageClass lookup err = %v, want NotFound for invalid CephStorageClass", getErr)
		}
	})

	t.Run("rbd_nil_spec_rejected_without_panic", func(t *testing.T) {
		cephSC := &storagev1alpha1.CephStorageClass{
			ObjectMeta: metav1.ObjectMeta{Name: "rbd-nil-spec"},
			Spec: storagev1alpha1.CephStorageClassSpec{
				StorageConnectionName: "cc-1",
				ReclaimPolicy:         "Delete",
				Type:                  storagev1alpha1.CephStorageClassTypeRBD,
				RBD:                   nil,
			},
		}

		valid, msg := validateCephStorageClassSpec(cephSC)
		if valid {
			t.Fatal("validateCephStorageClassSpec = true, want false when spec.rbd is nil")
		}
		if !strings.Contains(msg, "spec.rbd") {
			t.Errorf("validation message = %q, want it to reference spec.rbd", msg)
		}

		ctx := context.Background()
		cc := readyCephConnection()
		cl := newCephEngineTestClient(t, cephSC, cc)

		shouldRequeue, _, err := RunStorageClassEventReconcile(ctx, cl, cl, logger.NewNop(), cephSC, "d8-csi-ceph", nil)
		if err == nil {
			t.Fatal("RunStorageClassEventReconcile succeeded, want validation error")
		}
		if shouldRequeue {
			t.Error("shouldRequeue = true, want false for invalid spec")
		}

		sc := &v1.StorageClass{}
		if getErr := cl.Get(ctx, client.ObjectKey{Name: cephSC.Name}, sc); !apierrors.IsNotFound(getErr) {
			t.Fatalf("StorageClass lookup err = %v, want NotFound for invalid CephStorageClass", getErr)
		}
	})

	t.Run("valid_specs_with_and_without_data_pools", func(t *testing.T) {
		validSpecs := []struct {
			name string
			spec storagev1alpha1.CephStorageClassSpec
		}{
			{
				name: "rbd_distinct_data_pool",
				spec: storagev1alpha1.CephStorageClassSpec{
					StorageConnectionName: "cc-1",
					ReclaimPolicy:         "Delete",
					Type:                  storagev1alpha1.CephStorageClassTypeRBD,
					RBD: &storagev1alpha1.CephStorageClassRBD{
						DefaultFSType: "ext4",
						Pool:          "rbd-meta",
						DataPool:      "rbd-ec-data",
					},
				},
			},
			{
				name: "rbd_no_data_pool",
				spec: storagev1alpha1.CephStorageClassSpec{
					StorageConnectionName: "cc-1",
					ReclaimPolicy:         "Delete",
					Type:                  storagev1alpha1.CephStorageClassTypeRBD,
					RBD: &storagev1alpha1.CephStorageClassRBD{
						DefaultFSType: "ext4",
						Pool:          "rbd-meta",
					},
				},
			},
			{
				name: "cephfs_with_data_pool",
				spec: storagev1alpha1.CephStorageClassSpec{
					StorageConnectionName: "cc-1",
					ReclaimPolicy:         "Delete",
					Type:                  storagev1alpha1.CephStorageClassTypeCephFS,
					CephFS: &storagev1alpha1.CephStorageClassCephFS{
						FSName:   "myfs",
						DataPool: "cephfs-ec-data",
					},
				},
			},
		}

		for _, tc := range validSpecs {
			t.Run(tc.name, func(t *testing.T) {
				valid, msg := validateCephStorageClassSpec(&storagev1alpha1.CephStorageClass{
					ObjectMeta: metav1.ObjectMeta{Name: tc.name},
					Spec:       tc.spec,
				})
				if !valid {
					t.Errorf("validateCephStorageClassSpec = false (%q), want true", msg)
				}
			})
		}
	})
}

// TestRunStorageClassEventReconcileExistingWithoutDataPoolUnchanged verifies
// backward compatibility: pre-existing StorageClasses created without dataPool
// (RBD or CephFS) produce zero diff on subsequent reconciles and are
// neither updated nor recreated.
func TestRunStorageClassEventReconcileExistingWithoutDataPoolUnchanged(t *testing.T) {
	t.Setenv(config.MsCrcDataEnvName, "")

	const controllerNamespace = "d8-csi-ceph"
	ctx := context.Background()
	cc := readyCephConnection()
	secretName := internal.CephClusterConnectionSecretPrefix + cc.Name

	cases := []struct {
		name       string
		cephSC     *storagev1alpha1.CephStorageClass
		existingRV string
		existingID types.UID
		wantParams map[string]string
	}{
		{
			name: "rbd_without_data_pool",
			cephSC: &storagev1alpha1.CephStorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "existing-rbd-sc",
					Generation: 1,
					Finalizers: []string{CephStorageClassControllerFinalizerName},
				},
				Spec: storagev1alpha1.CephStorageClassSpec{
					StorageConnectionName: cc.Name,
					ReclaimPolicy:         "Delete",
					Type:                  storagev1alpha1.CephStorageClassTypeRBD,
					RBD: &storagev1alpha1.CephStorageClassRBD{
						DefaultFSType: "ext4",
						Pool:          "rbd-pool",
					},
				},
			},
			existingRV: "42",
			existingID: types.UID("uid-existing-rbd-sc"),
			wantParams: map[string]string{
				"clusterID": cc.Spec.ClusterID,
				"csi.storage.k8s.io/provisioner-secret-name":             secretName,
				"csi.storage.k8s.io/provisioner-secret-namespace":        controllerNamespace,
				"csi.storage.k8s.io/node-stage-secret-name":              secretName,
				"csi.storage.k8s.io/node-stage-secret-namespace":         controllerNamespace,
				"csi.storage.k8s.io/controller-expand-secret-name":       secretName,
				"csi.storage.k8s.io/controller-expand-secret-namespace":  controllerNamespace,
				"csi.storage.k8s.io/controller-publish-secret-name":      secretName,
				"csi.storage.k8s.io/controller-publish-secret-namespace": controllerNamespace,
				"imageFeatures":             defaultImageFeatures,
				"csi.storage.k8s.io/fstype": "ext4",
				"pool":                      "rbd-pool",
			},
		},
		{
			name: "cephfs_without_data_pool",
			cephSC: &storagev1alpha1.CephStorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "existing-cephfs-sc",
					Generation: 1,
					Finalizers: []string{CephStorageClassControllerFinalizerName},
				},
				Spec: storagev1alpha1.CephStorageClassSpec{
					StorageConnectionName: cc.Name,
					ReclaimPolicy:         "Delete",
					Type:                  storagev1alpha1.CephStorageClassTypeCephFS,
					CephFS: &storagev1alpha1.CephStorageClassCephFS{
						FSName: "myfs",
					},
				},
			},
			existingRV: "84",
			existingID: types.UID("uid-existing-cephfs-sc"),
			wantParams: map[string]string{
				"clusterID": cc.Spec.ClusterID,
				"csi.storage.k8s.io/provisioner-secret-name":            secretName,
				"csi.storage.k8s.io/provisioner-secret-namespace":       controllerNamespace,
				"csi.storage.k8s.io/node-stage-secret-name":             secretName,
				"csi.storage.k8s.io/node-stage-secret-namespace":        controllerNamespace,
				"csi.storage.k8s.io/controller-expand-secret-name":      secretName,
				"csi.storage.k8s.io/controller-expand-secret-namespace": controllerNamespace,
				"fsName": "myfs",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			existing, err := ConfigureStorageClass(tc.cephSC, controllerNamespace, cc.Spec.ClusterID, nil)
			if err != nil {
				t.Fatalf("ConfigureStorageClass: %v", err)
			}
			// Pin existing.Parameters to the pre-existing parameter map explicitly
			// so this test catches any regression that starts emitting empty keys.
			existing.Parameters = maps.Clone(tc.wantParams)
			existing.ResourceVersion = tc.existingRV
			existing.UID = tc.existingID

			cl, writes := newStorageClassUpdateClient(t, existing, cc, tc.cephSC)

			shouldRequeue, _, err := RunStorageClassEventReconcile(ctx, cl, cl, logger.NewNop(), tc.cephSC, controllerNamespace, nil)
			if err != nil {
				t.Fatalf("RunStorageClassEventReconcile: %v", err)
			}
			if shouldRequeue {
				t.Error("shouldRequeue = true, want false")
			}
			if writes.creates != 0 || writes.updates != 0 || writes.deletes != 0 {
				t.Errorf("StorageClass writes = {creates:%d updates:%d deletes:%d}, want zero writes", writes.creates, writes.updates, writes.deletes)
			}

			got := &v1.StorageClass{}
			if err := cl.Get(ctx, client.ObjectKey{Name: tc.cephSC.Name}, got); err != nil {
				t.Fatalf("reading back StorageClass: %v", err)
			}
			if got.ResourceVersion != tc.existingRV {
				t.Errorf("ResourceVersion = %q, want %q", got.ResourceVersion, tc.existingRV)
			}
			if got.UID != tc.existingID {
				t.Errorf("UID = %q, want %q", got.UID, tc.existingID)
			}
			if !maps.Equal(got.Parameters, tc.wantParams) {
				t.Errorf("Parameters = %v, want %v", got.Parameters, tc.wantParams)
			}
		})
	}
}

// TestRunStorageClassEventReconcileCreatesDataPoolParams verifies that new RBD
// and CephFS classes populate StorageClass parameters with dataPool/pool while
// keeping VolumeSnapshotClass parameters free of both keys.
func TestRunStorageClassEventReconcileCreatesDataPoolParams(t *testing.T) {
	t.Setenv(config.MsCrcDataEnvName, "")

	const controllerNamespace = "d8-csi-ceph"
	ctx := context.Background()
	cc := readyCephConnection()

	cases := []struct {
		name         string
		cephSC       *storagev1alpha1.CephStorageClass
		wantPool     string
		wantDataPool string
		wantDataKey  bool
		wantFSName   string
		wantFSKey    bool
	}{
		{
			name: "rbd_with_data_pool",
			cephSC: &storagev1alpha1.CephStorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "rbd-ec-sc", Generation: 1},
				Spec: storagev1alpha1.CephStorageClassSpec{
					StorageConnectionName: cc.Name,
					ReclaimPolicy:         "Delete",
					Type:                  storagev1alpha1.CephStorageClassTypeRBD,
					RBD: &storagev1alpha1.CephStorageClassRBD{
						DefaultFSType: "ext4",
						Pool:          "rbd-meta",
						DataPool:      "rbd-ec-data",
					},
				},
			},
			wantPool:     "rbd-meta",
			wantDataPool: "rbd-ec-data",
			wantDataKey:  true,
			wantFSKey:    false,
		},
		{
			name: "cephfs_with_data_pool",
			cephSC: &storagev1alpha1.CephStorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "cephfs-ec-sc", Generation: 1},
				Spec: storagev1alpha1.CephStorageClassSpec{
					StorageConnectionName: cc.Name,
					ReclaimPolicy:         "Delete",
					Type:                  storagev1alpha1.CephStorageClassTypeCephFS,
					CephFS: &storagev1alpha1.CephStorageClassCephFS{
						FSName:   "myfs",
						DataPool: "cephfs-ec-data",
					},
				},
			},
			wantPool:    "cephfs-ec-data",
			wantDataKey: false,
			wantFSName:  "myfs",
			wantFSKey:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cl := newCephEngineTestClient(t, tc.cephSC, cc)

			shouldRequeue, _, err := RunStorageClassEventReconcile(ctx, cl, cl, logger.NewNop(), tc.cephSC, controllerNamespace, nil)
			if err != nil {
				t.Fatalf("RunStorageClassEventReconcile: %v", err)
			}
			if shouldRequeue {
				t.Error("shouldRequeue = true, want false")
			}

			sc := &v1.StorageClass{}
			if err := cl.Get(ctx, client.ObjectKey{Name: tc.cephSC.Name}, sc); err != nil {
				t.Fatalf("reading back StorageClass: %v", err)
			}
			if got := sc.Parameters["pool"]; got != tc.wantPool {
				t.Errorf("StorageClass parameters[\"pool\"] = %q, want %q", got, tc.wantPool)
			}
			gotDataPool, hasDataPool := sc.Parameters["dataPool"]
			if hasDataPool != tc.wantDataKey || gotDataPool != tc.wantDataPool {
				t.Errorf("StorageClass parameters[\"dataPool\"] = %q (present=%t), want %q (present=%t)", gotDataPool, hasDataPool, tc.wantDataPool, tc.wantDataKey)
			}
			gotFSName, hasFSName := sc.Parameters["fsName"]
			if hasFSName != tc.wantFSKey || gotFSName != tc.wantFSName {
				t.Errorf("StorageClass parameters[\"fsName\"] = %q (present=%t), want %q (present=%t)", gotFSName, hasFSName, tc.wantFSName, tc.wantFSKey)
			}

			vsc := &snapshotv1.VolumeSnapshotClass{}
			if err := cl.Get(ctx, client.ObjectKey{Name: tc.cephSC.Name}, vsc); err != nil {
				t.Fatalf("reading back VolumeSnapshotClass: %v", err)
			}
			if vsc.Parameters["clusterID"] != cc.Spec.ClusterID {
				t.Errorf("VolumeSnapshotClass parameters[\"clusterID\"] = %q, want %q", vsc.Parameters["clusterID"], cc.Spec.ClusterID)
			}
			if val, ok := vsc.Parameters["dataPool"]; ok {
				t.Errorf("VolumeSnapshotClass must not have dataPool parameter, got %q", val)
			}
			if val, ok := vsc.Parameters["pool"]; ok {
				t.Errorf("VolumeSnapshotClass must not have pool parameter, got %q", val)
			}
		})
	}
}
