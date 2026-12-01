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
	"strings"
	"testing"

	v1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	storagev1alpha1 "github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/internal"
	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/logger"
)

const skipFsckKey = "storage.deckhouse.io/skip-fsck"

func TestGetStoragecClassParams_SkipFsck(t *testing.T) {
	classSpecs := map[string]storagev1alpha1.CephStorageClassSpec{
		"ext4": {
			Type: storagev1alpha1.CephStorageClassTypeRBD,
			RBD:  &storagev1alpha1.CephStorageClassRBD{DefaultFSType: "ext4", Pool: "pool"},
		},
		"xfs": {
			Type: storagev1alpha1.CephStorageClassTypeRBD,
			RBD:  &storagev1alpha1.CephStorageClassRBD{DefaultFSType: "xfs", Pool: "pool"},
		},
		"CephFS": {
			Type:   storagev1alpha1.CephStorageClassTypeCephFS,
			CephFS: &storagev1alpha1.CephStorageClassCephFS{FSName: "cephfs"},
		},
	}

	tests := []struct {
		name        string
		class       string
		annotations map[string]string
		want        string
		wantErr     bool
	}{
		{name: "no annotation", class: "ext4"},
		{name: "empty value", class: "ext4", annotations: map[string]string{skipFsckKey: ""}},
		{name: "false", class: "ext4", annotations: map[string]string{skipFsckKey: "false"}},
		{name: "true", class: "ext4", annotations: map[string]string{skipFsckKey: "true"}, want: "true"},
		{name: "true surrounded by blanks", class: "ext4", annotations: map[string]string{skipFsckKey: " true "}, want: "true"},
		{name: "true on XFS", class: "xfs", annotations: map[string]string{skipFsckKey: "true"}, want: "true"},
		{name: "true on CephFS", class: "CephFS", annotations: map[string]string{skipFsckKey: "true"}},
		{name: "invalid on CephFS", class: "CephFS", annotations: map[string]string{skipFsckKey: "yes"}},
		{name: "yes", class: "ext4", annotations: map[string]string{skipFsckKey: "yes"}, wantErr: true},
		{name: "capitalised", class: "ext4", annotations: map[string]string{skipFsckKey: "True"}, wantErr: true},
		{name: "number", class: "ext4", annotations: map[string]string{skipFsckKey: "1"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params, err := GetStoragecClassParams(&storagev1alpha1.CephStorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "ceph-sc", Annotations: tt.annotations},
				Spec:       classSpecs[tt.class],
			}, "d8-csi-ceph", "cluster-1")
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), skipFsckKey) {
					t.Fatalf("error = %v, want one naming %s", err, skipFsckKey)
				}
				return
			}
			if err != nil {
				t.Fatalf("building the parameters: %v", err)
			}
			got, ok := params[skipFsckKey]
			if ok != (tt.want != "") || got != tt.want {
				t.Errorf("parameter %s = %q (present: %t), want %q", skipFsckKey, got, ok, tt.want)
			}
		})
	}
}

func TestSkipFsckAnnotationChangeReachesTheStorageClass(t *testing.T) {
	const (
		controllerNamespace = "d8-csi-ceph"
		clusterID           = "cluster-1"
	)
	ctx := context.Background()
	log := logger.NewNop()

	withAnnotations := func(annotations map[string]string) *storagev1alpha1.CephStorageClass {
		cephSC := cephClassForConnectionTest()
		cephSC.Annotations = annotations
		return cephSC
	}
	plain := withAnnotations(nil)
	skipping := withAnnotations(map[string]string{skipFsckKey: "true"})

	for _, tt := range []struct {
		name     string
		from, to *storagev1alpha1.CephStorageClass
		want     string
	}{
		{name: "annotation set", from: plain, to: skipping, want: "true"},
		{name: "annotation removed", from: skipping, to: plain},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if !shouldEnqueueCephStorageClassUpdate(tt.from, tt.to) {
				t.Fatal("the annotation change does not reach the reconciler")
			}

			existing, err := ConfigureStorageClass(tt.from, controllerNamespace, clusterID, nil)
			if err != nil {
				t.Fatalf("configuring the storage class: %v", err)
			}
			existing.Annotations[defaultClassAnnotationKey] = "true"
			cl, writes := newStorageClassUpdateClient(t, existing)

			scList := &v1.StorageClassList{}
			if err := cl.List(ctx, scList); err != nil {
				t.Fatalf("listing storage classes: %v", err)
			}
			reconcileType, err := IdentifyReconcileFuncForStorageClass(log, scList, tt.to, controllerNamespace, clusterID, nil)
			if err != nil || reconcileType != internal.UpdateReconcile {
				t.Fatalf("reconcile type = %q (error: %v), want %q", reconcileType, err, internal.UpdateReconcile)
			}
			if _, _, err := reconcileStorageClassUpdateFunc(ctx, cl, log, scList, tt.to, controllerNamespace, clusterID, nil); err != nil {
				t.Fatalf("reconcile: %v", err)
			}

			got := &v1.StorageClass{}
			if err := cl.Get(ctx, client.ObjectKey{Name: tt.to.Name}, got); err != nil {
				t.Fatalf("reading back: %v", err)
			}
			if got.Parameters[skipFsckKey] != tt.want {
				t.Errorf("parameter %s = %q, want %q", skipFsckKey, got.Parameters[skipFsckKey], tt.want)
			}
			if got.Annotations[defaultClassAnnotationKey] != "true" {
				t.Error("the recreated StorageClass lost its default class annotation")
			}
			if writes.deletes != 1 || writes.creates != 1 {
				t.Errorf("deletes = %d, creates = %d, want one of each", writes.deletes, writes.creates)
			}
		})
	}
}

func TestInvalidSkipFsckAnnotationFailsTheCephStorageClass(t *testing.T) {
	cephSC := cephClassForConnectionTest()
	cephSC.Annotations = map[string]string{skipFsckKey: "yes"}
	cl := newCephClassConnectionTestClient(t, cephSC, cephConnectionWithReady(1, &metav1.Condition{
		Type: storagev1alpha1.ConditionTypeReady, Status: metav1.ConditionTrue,
		Reason: conditions.ReasonReconciled, ObservedGeneration: 1,
	}))

	_, ready, got, reconcileErr := reconcileCephClassAndPublish(t, cl, cephSC)
	if reconcileErr == nil {
		t.Fatal("the reconcile accepted an invalid value")
	}
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != conditions.ReasonReconcileFailed {
		t.Fatalf("Ready = %+v, want False/%s", ready, conditions.ReasonReconcileFailed)
	}
	if !strings.Contains(ready.Message, skipFsckKey) {
		t.Errorf("message = %q, want it to name %s", ready.Message, skipFsckKey)
	}
	if got.Status.Phase != internal.PhaseFailed {
		t.Errorf("phase = %q, want %q", got.Status.Phase, internal.PhaseFailed)
	}

	scList := &v1.StorageClassList{}
	if err := cl.List(context.Background(), scList); err != nil {
		t.Fatalf("listing storage classes: %v", err)
	}
	if len(scList.Items) != 0 {
		t.Errorf("%d StorageClasses were created from an invalid CephStorageClass", len(scList.Items))
	}
}
