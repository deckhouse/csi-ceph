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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	snapv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/api/v1alpha2"
	oldApi "github.com/deckhouse/csi-ceph/hooks/go/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/hooks/go/funcs"
)

const interruptedSecret = "csi-ceph-secret-for-ceph"

// One call of the hook fails, either before the API server acts on it or after,
// when only the answer is lost. Deckhouse then runs the hook again. Whichever
// call it was, no PersistentVolume may be lost or changed.
func TestMigrationConvergesAfterAnyFailedCall(t *testing.T) {
	failEachCall(t, 40, nil, nil, interruptedVolumes())
}

// The same for the run that restores what an earlier run has left.
func TestRestoreConvergesAfterAnyFailedCall(t *testing.T) {
	const (
		old    = "20250101-000000"
		newer  = "20250601-000000"
		class  = "ceph-rbd"
		remove = corev1.PersistentVolumeReclaimDelete
		retain = corev1.PersistentVolumeReclaimRetain
	)
	original := func(name string, policy corev1.PersistentVolumeReclaimPolicy) *corev1.PersistentVolume {
		return interruptedVolume(name, class, "rbd.csi.ceph.com", policy, true)
	}
	mark := func(pv *corev1.PersistentVolume) *corev1.PersistentVolume {
		pv.Annotations[funcs.PVAnnotationOriginalReclaimPolicy] = fmt.Sprintf(`{"policy":"Delete","uid":%q}`, pv.UID)
		pv.Spec.PersistentVolumeReclaimPolicy = retain
		return pv
	}
	terminating := func(pv *corev1.PersistentVolume) *corev1.PersistentVolume {
		now := metav1.Now()
		pv.DeletionTimestamp = &now
		return pv
	}
	foreign := func() *corev1.PersistentVolume {
		pv := original("foreign", remove)
		pv.Spec.CSI.VolumeHandle, pv.Spec.ClaimRef.UID = "handle-other", "claim-other"
		return pv
	}
	for _, tt := range []struct {
		name    string
		objects func(t *testing.T) []client.Object
		want    []*corev1.PersistentVolume
		pending []string
	}{
		{
			name: "one backup, missing and live",
			objects: func(t *testing.T) []client.Object {
				return []client.Object{
					backupObject(t, old, original("missing", remove)), backupObject(t, old, original("marked", remove)), backupObject(t, old, original("unmarked", remove)),
					mark(original("marked", remove)), original("unmarked", retain),
					claimOf(original("missing", remove)), claimOf(original("marked", remove)), claimOf(original("unmarked", remove)),
				}
			},
			want: []*corev1.PersistentVolume{original("missing", remove), original("marked", remove), original("unmarked", retain)},
		},
		{
			name: "one backup, terminating and without a claim",
			objects: func(t *testing.T) []client.Object {
				return []client.Object{
					backupObject(t, old, original("marked", remove)), backupObject(t, old, original("unmarked", remove)), backupObject(t, old, original("unclaimed", remove)),
					terminating(mark(original("marked", remove))), terminating(original("unmarked", retain)),
					claimOf(original("marked", remove)), claimOf(original("unmarked", remove)),
				}
			},
			want: []*corev1.PersistentVolume{original("marked", remove), original("unmarked", retain), original("unclaimed", retain)},
		},
		{
			name: "several backups and another volume",
			objects: func(t *testing.T) []client.Object {
				return []client.Object{
					backupObject(t, old, original("same", remove)), backupObject(t, newer, original("same", remove)),
					backupObject(t, old, original("different", retain)), backupObject(t, newer, original("different", remove)),
					backupObject(t, old, original("foreign", remove)), foreign(),
					claimOf(original("same", remove)), claimOf(original("different", remove)), claimOf(foreign()),
				}
			},
			want:    []*corev1.PersistentVolume{original("same", remove), original("different", retain), foreign()},
			pending: []string{old + "-persistentvolume-foreign"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) { failEachCall(t, 40, tt.objects, tt.pending, tt.want) })
	}
}

// failEachCall runs the hook on a cluster with the objects, or with the volumes
// to migrate when there are none, once for every call the hook makes.
func failEachCall(t *testing.T, atLeast int, objects func(t *testing.T) []client.Object, pending []string, want []*corev1.PersistentVolume) {
	quiet(t)
	started := BackupTime
	t.Cleanup(func() { BackupTime = started })

	for _, applied := range []bool{false, true} {
		calls := 0
		for failed := 1; ; failed++ {
			var cluster client.WithWatch
			if objects == nil {
				cluster = newInterruptedCluster(t)
			} else {
				cluster = newCluster(t, objects(t)...)
			}
			cl := &failingClient{failed: failed, applied: applied}
			BackupTime = started
			firstErr := migrateFromCephCSIModule(t.Context(), cl.wrap(cluster))
			if cl.calls < failed {
				if firstErr != nil {
					t.Fatalf("the migration without failures: %v", firstErr)
				}
				checkMigrated(t, cluster, "no failure", want, pending)
				break
			}
			calls = failed

			what := fmt.Sprintf("call %d (%s), applied %v", failed, cl.what, applied)
			// Every run of the hook is a new process.
			BackupTime = started.Add(time.Minute)
			if err := migrateFromCephCSIModule(t.Context(), cluster); err != nil {
				t.Errorf("%s: the next run failed: %v", what, err)
			}
			checkMigrated(t, cluster, what, want, pending)
		}
		if calls < atLeast {
			t.Fatalf("only %d calls, the test covers too little", calls)
		}
		t.Logf("applied %v: %d calls", applied, calls)
	}
}

// An admission error may quote the object it refuses.
func TestErrorsAndOutputDoNotCarryTheUserKey(t *testing.T) {
	for _, tt := range []struct {
		name   string
		refuse func(verb string, obj client.Object, dryRun bool) bool
	}{
		{"validation", func(verb string, obj client.Object, dryRun bool) bool {
			return verb == "create" && dryRun && isConnection(obj)
		}},
		{"create", func(verb string, obj client.Object, dryRun bool) bool {
			return verb == "create" && !dryRun && isConnection(obj)
		}},
		{"update of the driver", func(verb string, obj client.Object, _ bool) bool {
			_, driver := obj.(*oldApi.CephCSIDriver)
			return verb == "update" && driver
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			refused := false
			check := func(verb string, obj client.Object, dryRun bool) error {
				if !tt.refuse(verb, obj, dryRun) {
					return nil
				}
				refused = true
				return apierrors.NewBadRequest(fmt.Sprintf("spec.userKey: Invalid value: %q, %s, %s", interruptedUserKey, interruptedUserKey, strings.TrimSpace(interruptedUserKey)))
			}
			cl := interceptor.NewClient(newInterruptedCluster(t), interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					options := client.CreateOptions{}
					options.ApplyOptions(opts)
					if err := check("create", obj, len(options.DryRun) != 0); err != nil {
						return err
					}
					return cl.Create(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if err := check("update", obj, false); err != nil {
						return err
					}
					return cl.Update(ctx, obj, opts...)
				},
			})
			var err error
			printed := capture(t, func() { err = migrateFromCephCSIModule(t.Context(), cl) })
			if !refused || err == nil {
				t.Fatalf("refused %v, the error is lost: %v", refused, err == nil)
			}
			if strings.Contains(err.Error(), userKeyPart) {
				t.Error("the error has the user key")
			}
			if strings.Contains(printed, userKeyPart) {
				t.Error("the output has the user key")
			}
			if !strings.Contains(err.Error(), string(metav1.StatusReasonBadRequest)) {
				t.Errorf("the error does not tell the reason: %v", err)
			}
		})
	}
}

func isConnection(obj client.Object) bool {
	return strings.HasSuffix(fmt.Sprintf("%T", obj), ".CephClusterConnection")
}

func TestPrometheusOperatorReplicas(t *testing.T) {
	quiet(t)
	key := client.ObjectKey{Namespace: prometheusOperatorNamespace, Name: prometheusOperatorDeploymentName}
	operator := func(t *testing.T, cl client.Client) *appsv1.Deployment {
		t.Helper()
		deployment := &appsv1.Deployment{}
		if err := cl.Get(t.Context(), key, deployment); err != nil {
			t.Fatal(err)
		}
		return deployment
	}
	failScaleUp := func(cl client.WithWatch) client.Client {
		return interceptor.NewClient(cl, interceptor.Funcs{
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if deployment, ok := obj.(*appsv1.Deployment); ok && deployment.Name == key.Name && *deployment.Spec.Replicas != 0 {
					return apierrors.NewForbidden(appsv1.Resource("deployments"), key.Name, errors.New("test"))
				}
				return cl.Update(ctx, obj, opts...)
			},
		})
	}

	t.Run("a failed scale-up is done by a run without drivers", func(t *testing.T) {
		cluster := newInterruptedCluster(t)
		if err := migrateFromCephCSIModule(t.Context(), failScaleUp(cluster)); err != nil {
			t.Fatal(err)
		}
		if replicas := *operator(t, cluster).Spec.Replicas; replicas != 0 {
			t.Fatalf("%d replicas, the test proves nothing", replicas)
		}
		if err := migrateFromCephCSIModule(t.Context(), cluster); err != nil {
			t.Fatal(err)
		}
		if replicas := *operator(t, cluster).Spec.Replicas; replicas != operatorReplicas {
			t.Errorf("%d replicas, want %d", replicas, operatorReplicas)
		}
	})
	t.Run("a failed migration does not leave it at zero", func(t *testing.T) {
		cluster := newInterruptedCluster(t)
		cl := interceptor.NewClient(cluster, interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*corev1.PersistentVolume); ok {
					return apierrors.NewInternalError(errors.New("test"))
				}
				return cl.Delete(ctx, obj, opts...)
			},
		})
		if err := migrateFromCephCSIModule(t.Context(), cl); err == nil {
			t.Fatal("no error")
		}
		if replicas := *operator(t, cluster).Spec.Replicas; replicas != operatorReplicas {
			t.Errorf("%d replicas, want %d", replicas, operatorReplicas)
		}
	})
	t.Run("zero set by an administrator stays", func(t *testing.T) {
		cluster := newInterruptedCluster(t)
		deployment := operator(t, cluster)
		deployment.Spec.Replicas = new(int32)
		if err := cluster.Update(t.Context(), deployment); err != nil {
			t.Fatal(err)
		}
		if err := migrateFromCephCSIModule(t.Context(), cluster); err != nil {
			t.Fatal(err)
		}
		if replicas := *operator(t, cluster).Spec.Replicas; replicas != 0 {
			t.Errorf("scaled to %d replicas", replicas)
		}
	})
}

// What cannot be migrated must not cost the running workloads their CSI driver.
func TestInvalidDriverKeepsCSIComponents(t *testing.T) {
	quiet(t)
	for _, kind := range []string{"CephClusterConnection", "CephStorageClass"} {
		cluster := newInterruptedCluster(t)
		cl := interceptor.NewClient(cluster, interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				gvk, err := cl.GroupVersionKindFor(obj)
				if err != nil {
					return err
				}
				if gvk.Kind == kind {
					return apierrors.NewInvalid(gvk.GroupKind(), obj.GetName(), nil)
				}
				return cl.Create(ctx, obj, opts...)
			},
		})
		if err := migrateFromCephCSIModule(t.Context(), cl); !apierrors.IsInvalid(err) {
			t.Fatalf("%s: error %v, want Invalid", kind, err)
		}
		requireCSIComponents(t, cluster, kind)
	}
}

func TestFailedListKeepsCSIComponents(t *testing.T) {
	quiet(t)
	for _, kind := range []string{"CephClusterConnection", "CephStorageClass", "CephMetadataBackup"} {
		cluster := newInterruptedCluster(t)
		cl := interceptor.NewClient(cluster, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if gvk, _ := cl.GroupVersionKindFor(obj); gvk.Kind == kind {
					return apierrors.NewInternalError(errors.New("test"))
				}
				return cl.Get(ctx, key, obj, opts...)
			},
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if gvk, _ := cl.GroupVersionKindFor(list); gvk.Kind == kind+"List" {
					return apierrors.NewInternalError(errors.New("test"))
				}
				return cl.List(ctx, list, opts...)
			},
		})
		if err := migrateFromCephCSIModule(t.Context(), cl); !apierrors.IsInternalError(err) {
			t.Fatalf("%s: error %v, want the read error", kind, err)
		}
		requireCSIComponents(t, cluster, kind)
	}
}

func requireCSIComponents(t *testing.T, cl client.Client, what string) {
	t.Helper()
	key := client.ObjectKey{Namespace: funcs.ModuleNamespace, Name: "csi-controller-rbd"}
	if err := cl.Get(t.Context(), key, &appsv1.Deployment{}); err != nil {
		t.Errorf("%s: the CSI controller: %v", what, err)
	}
	key.Name = "csi-node-rbd"
	if err := cl.Get(t.Context(), key, &appsv1.DaemonSet{}); err != nil {
		t.Errorf("%s: the CSI node plugin: %v", what, err)
	}
}

type failingClient struct {
	failed, calls int
	applied       bool
	what          string
}

func (f *failingClient) call(what string, do func() error) error {
	f.calls++
	if f.calls != f.failed {
		return do()
	}
	f.what = what
	if f.applied {
		if err := do(); err != nil {
			return err
		}
	}
	return apierrors.NewInternalError(errors.New("injected failure"))
}

func (f *failingClient) wrap(cl client.WithWatch) client.Client {
	return interceptor.NewClient(cl, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return f.call(fmt.Sprintf("get %T %s", obj, key.Name), func() error { return cl.Get(ctx, key, obj, opts...) })
		},
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			return f.call(fmt.Sprintf("list %T", list), func() error { return cl.List(ctx, list, opts...) })
		},
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			return f.call(fmt.Sprintf("create %T %s", obj, obj.GetName()), func() error { return cl.Create(ctx, obj, opts...) })
		},
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			return f.call(fmt.Sprintf("update %T %s", obj, obj.GetName()), func() error { return cl.Update(ctx, obj, opts...) })
		},
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			return f.call(fmt.Sprintf("patch %T %s", obj, obj.GetName()), func() error { return cl.Patch(ctx, obj, patch, opts...) })
		},
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			return f.call(fmt.Sprintf("delete %T %s", obj, obj.GetName()), func() error { return cl.Delete(ctx, obj, opts...) })
		},
	})
}

const (
	// The key has a form that is trimmed and escaped when somebody quotes it.
	interruptedUserKey = " AQD\"secretSECRETsecretSECRET==\n"
	userKeyPart        = "secretSECRETsecretSECRET"
	operatorReplicas   = int32(2)
)

func interruptedVolume(name, class, driver string, policy corev1.PersistentVolumeReclaimPolicy, expand bool) *corev1.PersistentVolume {
	secret := corev1.SecretReference{Namespace: "d8-ceph-csi", Name: "csi-ceph"}
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, UID: types.UID(name + "-uid"), Finalizers: []string{"kubernetes.io/pv-protection"},
			Annotations: map[string]string{"pv.kubernetes.io/provisioned-by": driver},
		},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:                      corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			PersistentVolumeReclaimPolicy: policy, StorageClassName: class,
			ClaimRef: &corev1.ObjectReference{Kind: "PersistentVolumeClaim", Namespace: "app", Name: "data-" + name, UID: types.UID("claim-" + name)},
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
				Driver: driver, VolumeHandle: "handle-" + name, NodeStageSecretRef: secret.DeepCopy(),
			}},
		},
	}
	if expand {
		pv.Spec.CSI.ControllerExpandSecretRef = secret.DeepCopy()
	}
	return pv
}

func interruptedVolumes() []*corev1.PersistentVolume {
	return []*corev1.PersistentVolume{
		interruptedVolume("rbd-delete", "ceph-rbd", "rbd.csi.ceph.com", corev1.PersistentVolumeReclaimDelete, true),
		interruptedVolume("rbd-retain", "ceph-rbd", "rbd.csi.ceph.com", corev1.PersistentVolumeReclaimRetain, true),
		interruptedVolume("cephfs-delete", "ceph-fs", "cephfs.csi.ceph.com", corev1.PersistentVolumeReclaimDelete, false),
	}
}

func claimOf(pv *corev1.PersistentVolume) *corev1.PersistentVolumeClaim {
	ref := pv.Spec.ClaimRef
	return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name, UID: ref.UID}}
}

func backupObject(t *testing.T, date string, pv *corev1.PersistentVolume) *v1alpha1.CephMetadataBackup {
	t.Helper()
	pv.UID, pv.Finalizers = "", nil
	raw, err := json.Marshal(pv)
	if err != nil {
		t.Fatal(err)
	}
	return &v1alpha1.CephMetadataBackup{
		ObjectMeta: metav1.ObjectMeta{Name: date + "-persistentvolume-" + pv.Name, Labels: map[string]string{
			funcs.BackupDateLabelKey: date, funcs.BackupSourceLabelKey: CephCSIMigrateBackupSource,
			funcs.ResourceKindLabelKey: funcs.ResourceKindPersistentVolume, funcs.PVRecreatedSuccesfullyLabelKey: funcs.LabelValueFalse,
		}},
		Spec: v1alpha1.CephMetadataBackupSpec{Data: base64.StdEncoding.EncodeToString(raw)},
	}
}

func newInterruptedCluster(t *testing.T) client.WithWatch {
	t.Helper()
	var objects []client.Object
	for _, pv := range interruptedVolumes() {
		objects = append(objects, pv, claimOf(pv))
	}
	return newCluster(t, objects...)
}

// newCluster deletes PersistentVolumes the way a cluster does: they stay until
// their protection finalizer is removed, and the preconditions count.
func newCluster(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	interval := funcs.PVDeletionPollInterval
	funcs.PVDeletionPollInterval = time.Millisecond
	t.Cleanup(func() { funcs.PVDeletionPollInterval = interval })
	// Only what the hook uses: the fake client maps the whole scheme on every write.
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, snapv1.AddToScheme, oldApi.AddToScheme, v1alpha1.AddToScheme, v1alpha2.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	expand := true
	csiMeta := func(name, app string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: funcs.ModuleNamespace, Name: name, Labels: map[string]string{"app": app}}
	}
	replicas := operatorReplicas
	objects = append(objects,
		&oldApi.CephCSIDriver{
			ObjectMeta: metav1.ObjectMeta{Name: "ceph"},
			Spec: oldApi.CephCSIDriverSpec{
				ClusterID: "id", UserID: "admin", UserKey: interruptedUserKey, Monitors: []string{"10.0.0.1:6789"},
				RBD: &oldApi.RBDConfig{StorageClasses: []oldApi.RBDStorageClass{
					{NamePostfix: "rbd", Pool: "pool", ReclaimPolicy: "Delete", AllowVolumeExpansion: &expand, DefaultFSType: "ext4"},
				}},
				CephFS: &oldApi.CephFSConfig{StorageClasses: []oldApi.CephFSStorageClass{{NamePostfix: "fs", FsName: "cephfs", ReclaimPolicy: "Delete"}}},
			},
		},
		&appsv1.Deployment{ObjectMeta: csiMeta("csi-controller-rbd", "csi-controller")},
		&appsv1.DaemonSet{ObjectMeta: csiMeta("csi-node-rbd", "csi-node")},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: prometheusOperatorNamespace, Name: prometheusOperatorDeploymentName}, Spec: appsv1.DeploymentSpec{Replicas: &replicas}},
		&snapv1.VolumeSnapshotClass{
			ObjectMeta: metav1.ObjectMeta{Name: "snapshots"}, Driver: "rbd.csi.ceph.com",
			Parameters: map[string]string{funcs.CSISnapshotterSecretNameKey: "csi-ceph", funcs.CSISnapshotterSecretNamespaceKey: "d8-ceph-csi"},
		},
	)
	created := 0
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if pv, ok := obj.(*corev1.PersistentVolume); ok {
				created++
				pv.UID = types.UID(fmt.Sprintf("created-%d", created))
			}
			return cl.Create(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*corev1.PersistentVolume); ok {
				pv := &corev1.PersistentVolume{}
				if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), pv); err != nil {
					return err
				}
				options := client.DeleteOptions{}
				options.ApplyOptions(opts)
				if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != pv.UID ||
					options.Preconditions.ResourceVersion != nil && *options.Preconditions.ResourceVersion != pv.ResourceVersion {
					return apierrors.NewConflict(schema.GroupResource{Resource: "persistentvolumes"}, pv.Name, errors.New("no matching precondition"))
				}
				if pv.DeletionTimestamp != nil {
					return nil
				}
				if len(pv.Finalizers) == 0 {
					pv.Finalizers = []string{"kubernetes.io/pv-protection"}
					if err := cl.Update(ctx, pv); err != nil {
						return err
					}
				}
				// The preconditions have been checked above.
				return cl.Delete(ctx, pv)
			}
			return cl.Delete(ctx, obj, opts...)
		},
	}).Build()
}

func checkMigrated(t *testing.T, cl client.Client, what string, volumes []*corev1.PersistentVolume, wantPending []string) {
	t.Helper()
	for _, want := range volumes {
		pv := &corev1.PersistentVolume{}
		if err := cl.Get(t.Context(), client.ObjectKeyFromObject(want), pv); err != nil {
			t.Errorf("%s: %v", what, err)
			continue
		}
		if pv.DeletionTimestamp != nil {
			t.Errorf("%s: %s is being deleted", what, pv.Name)
		}
		if pv.Spec.PersistentVolumeReclaimPolicy != want.Spec.PersistentVolumeReclaimPolicy {
			t.Errorf("%s: %s has the reclaim policy %s", what, pv.Name, pv.Spec.PersistentVolumeReclaimPolicy)
		}
		if pv.Spec.CSI.VolumeHandle != want.Spec.CSI.VolumeHandle || !equality.Semantic.DeepEqual(pv.Spec.ClaimRef, want.Spec.ClaimRef) {
			t.Errorf("%s: %s is the volume %s of the claim %v", what, pv.Name, pv.Spec.CSI.VolumeHandle, pv.Spec.ClaimRef)
		}
		if mark, present := pv.Annotations[funcs.PVAnnotationOriginalReclaimPolicy]; present {
			t.Errorf("%s: %s has the annotation of the migration: %s", what, pv.Name, mark)
		}
		if ref := pv.Spec.CSI.NodeStageSecretRef; ref.Name != interruptedSecret || ref.Namespace != funcs.ModuleNamespace {
			t.Errorf("%s: %s uses the secret %v", what, pv.Name, ref)
		}
	}
	pending, err := funcs.PendingPVBackupNames(t.Context(), cl, CephCSIMigrateBackupSource)
	if err != nil || !slices.Equal(pending, wantPending) {
		t.Errorf("%s: pending backups %v, error %v", what, pending, err)
	}
	operator := &appsv1.Deployment{}
	err = cl.Get(t.Context(), client.ObjectKey{Namespace: prometheusOperatorNamespace, Name: prometheusOperatorDeploymentName}, operator)
	if err != nil || *operator.Spec.Replicas != operatorReplicas || len(operator.Annotations) != 0 {
		t.Errorf("%s: prometheus-operator has %v replicas, annotations %v, error %v", what, operator.Spec.Replicas, operator.Annotations, err)
	}
	driver := &oldApi.CephCSIDriver{}
	if err := cl.Get(t.Context(), client.ObjectKey{Name: "ceph"}, driver); err != nil || driver.Labels[CephCSIMigratedLabel] != CephCSIMigratedLabelValueTrue {
		t.Errorf("%s: the driver is not migrated: %v %v", what, driver.Labels, err)
	}
	class := &snapv1.VolumeSnapshotClass{}
	if err := cl.Get(t.Context(), client.ObjectKey{Name: "snapshots"}, class); err != nil || class.Parameters[funcs.CSISnapshotterSecretNameKey] != interruptedSecret {
		t.Errorf("%s: the VolumeSnapshotClass uses %v: %v", what, class.Parameters, err)
	}
}

// quiet drops the progress the hook prints, hundreds of runs would flood the log.
func quiet(t *testing.T) {
	t.Helper()
	stdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _, _ = io.Copy(io.Discard, r) }()
	os.Stdout = w
	t.Cleanup(func() {
		os.Stdout = stdout
		_ = w.Close()
		<-done
	})
}

func capture(t *testing.T, run func()) string {
	t.Helper()
	stdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	printed := make(chan string)
	go func() { raw, _ := io.ReadAll(r); printed <- string(raw) }()
	os.Stdout = w
	func() {
		defer func() { os.Stdout = stdout; _ = w.Close() }()
		run()
	}()
	return <-printed
}

func decodeBackup(t *testing.T, backup *v1alpha1.CephMetadataBackup) *corev1.PersistentVolume {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(backup.Spec.Data)
	if err != nil {
		t.Fatal(err)
	}
	pv := &corev1.PersistentVolume{}
	if err := json.Unmarshal(raw, pv); err != nil {
		t.Fatal(err)
	}
	return pv
}
