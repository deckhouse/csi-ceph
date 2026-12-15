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
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storagev1alpha1 "github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/internal"
	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/logger"
)

func cephClassWithStorageConnectionName() *storagev1alpha1.CephStorageClass {
	cephSC := cephClassForConnectionTest()
	cephSC.Spec.ClusterConnectionName = ""
	cephSC.Spec.StorageConnectionName = "cc-1"
	return cephSC
}

func TestCephStorageClassReadsStorageConnectionName(t *testing.T) {
	cephSC := cephClassWithStorageConnectionName()
	cc := cephConnectionWithReady(1, &metav1.Condition{
		Type: storagev1alpha1.ConditionTypeReady, Status: metav1.ConditionTrue,
		Reason: conditions.ReasonReconciled, ObservedGeneration: 1,
	})
	cl := newCephClassConnectionTestClient(t, cephSC, cc)

	_, ready, got, reconcileErr := reconcileCephClassAndPublish(t, cl, cephSC)
	if reconcileErr != nil {
		t.Fatalf("reconcile: %v", reconcileErr)
	}
	if ready == nil || ready.Status != metav1.ConditionTrue {
		t.Fatalf("Ready = %+v, want True", ready)
	}

	sc := &v1.StorageClass{}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: cephSC.Name}, sc); err != nil {
		t.Fatalf("reading the StorageClass: %v", err)
	}
	secret := internal.CephClusterConnectionSecretPrefix + "cc-1"
	for key, value := range sc.Parameters {
		if strings.HasSuffix(key, "-secret-name") && value != secret {
			t.Errorf("parameter %s = %q, want %q", key, value, secret)
		}
	}
	if sc.Parameters["clusterID"] != "cluster-id" {
		t.Errorf("clusterID = %q, want the one of cc-1", sc.Parameters["clusterID"])
	}

	deprecated := conditions.Get(got.Status.Conditions, storagev1alpha1.ConditionTypeDeprecatedFieldsInUse)
	if deprecated == nil || deprecated.Status != metav1.ConditionFalse || deprecated.Reason != storagev1alpha1.ReasonNoDeprecatedFields {
		t.Errorf("DeprecatedFieldsInUse = %+v, want False/%s", deprecated, storagev1alpha1.ReasonNoDeprecatedFields)
	}
}

func TestCephStorageClassWaitsForAMissingStorageConnection(t *testing.T) {
	cephSC := cephClassWithStorageConnectionName()
	cl := newCephClassConnectionTestClient(t, cephSC)

	_, ready, _, reconcileErr := reconcileCephClassAndPublish(t, cl, cephSC)
	if reconcileErr == nil {
		t.Fatal("a class without its connection must not be Ready")
	}
	if ready == nil || ready.Reason != conditions.ReasonWaitingForDependency || ready.Message != `CephClusterConnection "cc-1" does not exist` {
		t.Fatalf("Ready = %+v, want WaitingForDependency on cc-1", ready)
	}
}

func TestDeprecatedFieldsCondition(t *testing.T) {
	for _, tc := range []struct {
		name       string
		change     func(*storagev1alpha1.CephStorageClass)
		status     metav1.ConditionStatus
		reason     string
		inMessages []string
	}{
		{
			name: "storageConnectionName",
			change: func(sc *storagev1alpha1.CephStorageClass) {
				sc.Spec.ClusterConnectionName, sc.Spec.StorageConnectionName = "", "cc-1"
			},
			status: metav1.ConditionFalse,
			reason: storagev1alpha1.ReasonNoDeprecatedFields,
		},
		{
			name:       "clusterConnectionName",
			change:     func(*storagev1alpha1.CephStorageClass) {},
			status:     metav1.ConditionTrue,
			reason:     storagev1alpha1.ReasonClusterConnectionNameDeprecated,
			inMessages: []string{"spec.clusterConnectionName", "spec.storageConnectionName"},
		},
		{
			name: "clusterAuthenticationName",
			change: func(sc *storagev1alpha1.CephStorageClass) {
				sc.Spec.ClusterConnectionName, sc.Spec.StorageConnectionName = "", "cc-1"
				sc.Spec.ClusterAuthenticationName = "auth"
			},
			status:     metav1.ConditionTrue,
			reason:     storagev1alpha1.ReasonClusterAuthenticationNameDeprecated,
			inMessages: []string{"spec.clusterAuthenticationName is ignored"},
		},
		{
			name:       "both",
			change:     func(sc *storagev1alpha1.CephStorageClass) { sc.Spec.ClusterAuthenticationName = "auth" },
			status:     metav1.ConditionTrue,
			reason:     storagev1alpha1.ReasonClusterConnectionNameDeprecated,
			inMessages: []string{"spec.clusterConnectionName", "spec.clusterAuthenticationName"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cephSC := cephClassForConnectionTest()
			cephSC.Generation = 4
			tc.change(cephSC)
			got := deprecatedFieldsCondition(cephSC)
			if got.Type != storagev1alpha1.ConditionTypeDeprecatedFieldsInUse || got.Status != tc.status || got.Reason != tc.reason || got.ObservedGeneration != 4 {
				t.Fatalf("condition = %+v, want %s/%s at generation 4", got, tc.status, tc.reason)
			}
			for _, m := range tc.inMessages {
				if !strings.Contains(got.Message, m) {
					t.Errorf("message %q does not name %q", got.Message, m)
				}
			}
		})
	}
}

func TestConnectionHandlersFollowStorageConnectionName(t *testing.T) {
	cephSC := cephClassWithStorageConnectionName()
	cl := newCephClassConnectionTestClient(t, cephSC)

	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()
	cephStorageClassConnectionHandler().Create(context.Background(), event.TypedCreateEvent[*storagev1alpha1.CephStorageClass]{Object: cephSC}, q)
	if item, _ := q.Get(); item.Name != "cc-1" {
		t.Errorf("the class enqueued the connection %q, want cc-1", item.Name)
	}

	classes := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer classes.ShutDown()
	cc := cephConnectionWithReady(1, nil)
	cephClusterConnectionClassHandler(cl, logger.NewNop()).Create(context.Background(), event.TypedCreateEvent[*storagev1alpha1.CephClusterConnection]{Object: cc}, classes)
	if classes.Len() != 1 {
		t.Fatalf("the connection enqueued %d classes, want 1", classes.Len())
	}
	if item, _ := classes.Get(); item.Name != cephSC.Name {
		t.Errorf("the connection enqueued the class %q, want %q", item.Name, cephSC.Name)
	}
}
