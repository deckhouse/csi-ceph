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
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	snapv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/csi-ceph/api/v1alpha1"
	oldApi "github.com/deckhouse/csi-ceph/hooks/go/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/hooks/go/funcs"
	"github.com/deckhouse/sds-common-lib/crdtest"
)

type existingCase struct {
	name, kind, object, version string
	spec                        map[string]any
	// differs is the field the error names, empty when the object is accepted.
	differs string
	// warns is what the output names although the object is accepted.
	warns string
}

func existingCases() []existingCase {
	with := func(base map[string]any, field string, value any) map[string]any {
		spec := map[string]any{field: value}
		for k, v := range base {
			if k != field {
				spec[k] = v
			}
		}
		return spec
	}
	group := func(name string) map[string]any { return map[string]any{"subvolumeGroup": name} }
	connection := map[string]any{"clusterID": "id", "userID": "admin", "userKey": testUserKey, "monitors": []any{"10.0.0.1:6789"}}
	class := map[string]any{"storageConnectionName": "ceph", "type": "RBD", "reclaimPolicy": "Retain", "pool": "pool"}
	oldClass := map[string]any{"clusterConnectionName": "ceph", "type": "RBD", "reclaimPolicy": "Retain", "rbd": map[string]any{"pool": "pool"}}
	fsClass := map[string]any{"storageConnectionName": "ceph", "type": "CephFS", "reclaimPolicy": "Delete", "cephFS": map[string]any{"fsName": "other"}}

	conn := func(name, version string, spec map[string]any, differs, warns string) existingCase {
		return existingCase{name, funcs.CephClusterConnectionKind, "ceph", version, spec, differs, warns}
	}
	rbd := func(name, version string, spec map[string]any, differs string) existingCase {
		return existingCase{name, funcs.CephStorageClassKind, rbdClassName, version, spec, differs, ""}
	}
	return []existingCase{
		conn("the same connection", "v1alpha2", connection, "", ""),
		conn("the same connection in v1alpha1", "v1alpha1", connection, "", ""),
		conn("the default subvolume group by name", "v1alpha2", with(connection, "cephFS", group("csi")), "", ""),
		conn("other monitors", "v1alpha2", with(connection, "monitors", []any{"10.0.0.9:6789"}), "", ""),
		conn("a rotated key", "v1alpha2", with(connection, "userKey", otherUserKey), "", "userKey"),
		conn("another user", "v1alpha2", with(connection, "userID", "other"), "", "userID"),
		conn("another cluster", "v1alpha2", with(connection, "clusterID", "other"), "clusterID", ""),
		conn("another subvolume group", "v1alpha2", with(connection, "cephFS", group("other")), "cephFS.subvolumeGroup", ""),
		rbd("the same class", "v1alpha2", class, ""),
		rbd("the same class in v1alpha1", "v1alpha1", oldClass, ""),
		rbd("another connection", "v1alpha2", with(class, "storageConnectionName", "other"), "storageConnectionName|clusterConnectionName"),
		rbd("another pool", "v1alpha2", with(class, "pool", "other"), "pool|rbd.pool"),
		rbd("another pool in v1alpha1", "v1alpha1", with(oldClass, "rbd", map[string]any{"pool": "other"}), "pool|rbd.pool"),
		rbd("another type", "v1alpha2", with(class, "type", "CephFS"), "type"),
		{"another file system", funcs.CephStorageClassKind, cephFSClassName, "v1alpha2", fsClass, "cephFS.fsName", ""},
	}
}

func cephFSVolume() *corev1.PersistentVolume {
	pv := volume()
	pv.Name, pv.Spec.StorageClassName = "pv-fs", cephFSClassName
	pv.Spec.CSI.Driver, pv.Spec.CSI.VolumeHandle = "cephfs.csi.ceph.com", "handle-fs"
	return pv
}

func csiController() *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: funcs.ModuleNamespace, Name: "csi-controller-rbd", Labels: map[string]string{"app": "csi-controller"},
	}}
}

// An object is accepted only when it leads to the same Ceph data, and otherwise
// every PV stays as it is. It may be there before the migration, or appear
// between the first read and the create; the hook run again finds it as well.
func TestExistingObjects(t *testing.T) {
	for _, tt := range existingCases() {
		for _, appears := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/appears=%v", tt.name, appears), func(t *testing.T) {
				present := !appears
				cl := newFakeClient(t, interceptor.Funcs{
					Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						options := client.CreateOptions{}
						options.ApplyOptions(opts)
						gvk, err := cl.GroupVersionKindFor(obj)
						if err != nil {
							return err
						}
						if gvk.Kind == tt.kind && obj.GetName() == tt.object {
							if present {
								t.Error("the hook tries to create an object it has seen")
							}
							if len(options.DryRun) == 0 {
								present = true
								return apierrors.NewAlreadyExists(schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}, obj.GetName())
							}
						}
						return cl.Create(ctx, obj, opts...)
					},
					Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						u, ok := obj.(*unstructured.Unstructured)
						if !ok || !present || u.GetKind() != tt.kind || key.Name != tt.object {
							return cl.Get(ctx, key, obj, opts...)
						}
						if u.GroupVersionKind().Version != tt.version {
							return apierrors.NewInternalError(errors.New("conversion webhook for storage.deckhouse.io/v1alpha1 failed"))
						}
						u.SetName(key.Name)
						u.Object["spec"] = tt.spec
						return nil
					},
				}, driverWithDefaultGroup(), volume(), cephFSVolume(), csiController())
				before := &corev1.PersistentVolumeList{}
				if err := cl.List(t.Context(), before); err != nil {
					t.Fatal(err)
				}

				for run := range 2 {
					var err error
					printed := capture(t, func() { err = migrateFromCephCSIModule(t.Context(), cl) })
					if !present {
						t.Fatal("the object was not created, the test proves nothing")
					}
					for _, key := range []string{testUserKey, otherUserKey} {
						if strings.Contains(printed, key) || err != nil && strings.Contains(err.Error(), key) {
							t.Error("the output or the error has a user key")
						}
					}
					after := &corev1.PersistentVolumeList{}
					if err := cl.List(t.Context(), after); err != nil {
						t.Fatal(err)
					}
					if tt.differs == "" {
						if err != nil {
							t.Fatal(err)
						}
						for _, pv := range after.Items {
							if pv.Spec.CSI.NodeStageSecretRef.Name != newSecret {
								t.Errorf("%s is not migrated", pv.Name)
							}
						}
						if run == 0 && tt.warns != "" && !strings.Contains(printed, "WARNING: CephClusterConnection ceph is used as it is: the existing object differs from the CephCSIDriver in "+tt.warns) {
							t.Errorf("no warning about %s", tt.warns)
						}
						continue
					}
					if err == nil || !strings.HasSuffix(err.Error(), " in "+tt.differs) {
						t.Errorf("run %d: the error does not name %s alone: %v", run, tt.differs, err)
					}
					if !reflect.DeepEqual(before.Items, after.Items) {
						t.Errorf("run %d: PersistentVolumes changed", run)
					}
					backups := &v1alpha1.CephMetadataBackupList{}
					if err := cl.List(t.Context(), backups); err != nil {
						t.Fatal(err)
					}
					if len(backups.Items) != 0 {
						t.Errorf("run %d: %d backups of PersistentVolumes", run, len(backups.Items))
					}
					if !appears {
						if err := cl.Get(t.Context(), client.ObjectKeyFromObject(csiController()), &appsv1.Deployment{}); err != nil {
							t.Errorf("run %d: the CSI controller is stopped for nothing: %v", run, err)
						}
					}
				}
			})
		}
	}
}

func driverWithDefaultGroup() *oldApi.CephCSIDriver {
	d := driver()
	d.Spec.CephFS.SubvolumeGroup = ""
	return d
}

// An object that no PersistentVolume is waiting for is the business of the
// administrator: it must not hold up the module.
func TestExistingObjectsWithNothingToMigrate(t *testing.T) {
	migrated := volume()
	ref := corev1.SecretReference{Namespace: funcs.ModuleNamespace, Name: newSecret}
	migrated.Spec.CSI.NodeStageSecretRef, migrated.Spec.CSI.ControllerExpandSecretRef = &ref, &ref
	migrated.Annotations[funcs.PVAnnotationProvisionerDeletionSecretNamespace] = funcs.ModuleNamespace
	migrated.Annotations[funcs.PVAnnotationProvisionerDeletionSecretName] = newSecret
	for _, tt := range existingCases() {
		t.Run(tt.name, func(t *testing.T) {
			object := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": storageGroup + "/v1alpha2", "kind": tt.kind, "metadata": map[string]any{"name": tt.object}, "spec": tt.spec,
			}}
			if tt.version != "v1alpha2" {
				t.Skip("the version does not matter here")
			}
			cl := newFakeClient(t, interceptor.Funcs{}, driverWithDefaultGroup(), migrated.DeepCopy(), object)
			var err error
			printed := capture(t, func() { err = migrateFromCephCSIModule(t.Context(), cl) })
			if err != nil {
				t.Fatalf("the module is held up: %v", err)
			}
			if tt.differs != "" && (!strings.Contains(printed, "WARNING") || !strings.Contains(printed, tt.differs)) {
				t.Errorf("no warning about %s", tt.differs)
			}
		})
	}

	t.Run("a volume that is only in a backup counts", func(t *testing.T) {
		object := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": storageGroup + "/v1alpha2", "kind": funcs.CephClusterConnectionKind, "metadata": map[string]any{"name": "ceph"},
			"spec": map[string]any{"clusterID": "other"},
		}}
		cl := newFakeClient(t, interceptor.Funcs{}, driverWithDefaultGroup(), object, csiController(), backupObject(t, "20250101-000000", volume()))
		err := migrateFromCephCSIModule(t.Context(), cl)
		if err == nil || !strings.HasSuffix(err.Error(), " in clusterID") {
			t.Fatalf("error %v", err)
		}
		if err := cl.Get(t.Context(), client.ObjectKeyFromObject(csiController()), &appsv1.Deployment{}); err != nil {
			t.Errorf("the CSI controller is stopped for nothing: %v", err)
		}
	})
	t.Run("the subvolume group does not matter without CephFS", func(t *testing.T) {
		object := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": storageGroup + "/v1alpha2", "kind": funcs.CephClusterConnectionKind, "metadata": map[string]any{"name": "ceph"},
			"spec": map[string]any{"clusterID": "id", "userID": "admin", "userKey": testUserKey, "cephFS": map[string]any{"subvolumeGroup": "other"}},
		}}
		d := driver()
		d.Spec.CephFS = nil
		cl := newFakeClient(t, interceptor.Funcs{}, d, volume(), object)
		if err := migrateFromCephCSIModule(t.Context(), cl); err != nil {
			t.Fatal(err)
		}
	})
}

func snapshotConnection() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": storageGroup + "/v1alpha2", "kind": funcs.CephClusterConnectionKind,
		"metadata": map[string]any{"name": "ceph"}, "spec": map[string]any{"clusterID": "id"},
	}}
}

// While the connections cannot be read, the hook before Helm gives way. The
// scheduled one migrates the classes once they can.
func TestSnapshotClassesAreRetried(t *testing.T) {
	for name, failure := range map[string]error{
		"conversion":        apierrors.NewInternalError(errors.New("conversion webhook for storage.deckhouse.io/v1alpha1 failed")),
		"too many requests": apierrors.NewTooManyRequests("storage is (re)initializing", 1),
		"timeout":           apierrors.NewTimeoutError("request did not complete", 1),
	} {
		t.Run(name, func(t *testing.T) {
			failing, scheduled := true, false
			cl := newFakeClient(t, interceptor.Funcs{
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*unstructured.UnstructuredList); ok && failing {
						return failure
					}
					if _, ok := list.(*corev1.PersistentVolumeList); ok && scheduled {
						t.Error("the scheduled hook lists PersistentVolumes")
					}
					return cl.List(ctx, list, opts...)
				},
			}, snapshotClass(), snapshotConnection())
			requireSecret := func(want string) {
				t.Helper()
				class := &snapv1.VolumeSnapshotClass{}
				get(t, cl, "snapshots", class)
				if got := class.Parameters[funcs.CSISnapshotterSecretNameKey]; got != want {
					t.Fatalf("the class uses %s, want %s", got, want)
				}
			}
			if err := migrateFromCephCSIModule(t.Context(), cl); err != nil {
				t.Fatalf("the hook holds Helm up: %v", err)
			}
			scheduled = true
			if err := retrySnapshotClasses(t.Context(), cl); err != nil {
				t.Fatal(err)
			}
			requireSecret("csi-ceph")
			failing = false
			if err := retrySnapshotClasses(t.Context(), cl); err != nil {
				t.Fatal(err)
			}
			requireSecret(newSecret)
		})
	}
}

// A failure in the middle must leave something for the next run to find.
func TestSnapshotContentFailureIsRetried(t *testing.T) {
	className := "snapshots"
	content := &snapv1.VolumeSnapshotContent{Spec: snapv1.VolumeSnapshotContentSpec{Driver: "rbd.csi.ceph.com", VolumeSnapshotClassName: &className}}
	content.Name = "content"
	failed := false
	cl := newFakeClient(t, interceptor.Funcs{
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*snapv1.VolumeSnapshotContent); ok && !failed {
				failed = true
				return apierrors.NewTooManyRequests("test", 1)
			}
			return cl.Update(ctx, obj, opts...)
		},
	}, snapshotClass(), content, snapshotConnection())
	if err := retrySnapshotClasses(t.Context(), cl); !apierrors.IsTooManyRequests(err) {
		t.Fatalf("error %v", err)
	}
	if err := retrySnapshotClasses(t.Context(), cl); err != nil {
		t.Fatal(err)
	}
	get(t, cl, "content", content)
	if content.Annotations[funcs.VSCAnnotationDeletionSecretName] != newSecret {
		t.Fatalf("the VolumeSnapshotContent uses %v", content.Annotations)
	}
}

// The snapshot controller copies the secret of the class to a new content. It may
// have read the class before the switch.
func TestSnapshotContentCreatedDuringTheMigration(t *testing.T) {
	newContent := func(namespace, secret string) *snapv1.VolumeSnapshotContent {
		className := "snapshots"
		content := &snapv1.VolumeSnapshotContent{Spec: snapv1.VolumeSnapshotContentSpec{Driver: "rbd.csi.ceph.com", VolumeSnapshotClassName: &className}}
		content.Name = "content"
		content.Annotations = map[string]string{
			funcs.VSCAnnotationDeletionSecretName: secret, funcs.VSCAnnotationDeletionSecretNamespace: namespace,
		}
		return content
	}
	requireSecret := func(t *testing.T, cl client.Client, want string) {
		t.Helper()
		content := &snapv1.VolumeSnapshotContent{}
		get(t, cl, "content", content)
		if got := content.Annotations[funcs.VSCAnnotationDeletionSecretName]; got != want {
			t.Errorf("the content uses the secret %s, want %s", got, want)
		}
	}
	label := func(t *testing.T, cl client.Client) string {
		t.Helper()
		class := &snapv1.VolumeSnapshotClass{}
		get(t, cl, "snapshots", class)
		return class.Labels[CephCSIMigratedLabel]
	}

	t.Run("before the class is switched", func(t *testing.T) {
		created := false
		cl := newFakeClient(t, interceptor.Funcs{
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*snapv1.VolumeSnapshotClass); ok && !created {
					created = true
					if err := cl.Create(ctx, newContent(oldNamespace, "csi-ceph")); err != nil {
						return err
					}
				}
				return cl.Update(ctx, obj, opts...)
			},
		}, snapshotClass(), snapshotConnection())
		if err := retrySnapshotClasses(t.Context(), cl); err != nil {
			t.Fatal(err)
		}
		requireSecret(t, cl, newSecret)
		if got := label(t, cl); got != CephCSIMigratedLabelValueTrue {
			t.Errorf("the label of the class is %q", got)
		}
	})
	t.Run("from a stale cache after the class is complete", func(t *testing.T) {
		cl := newFakeClient(t, interceptor.Funcs{}, snapshotClass(), snapshotConnection())
		if err := retrySnapshotClasses(t.Context(), cl); err != nil {
			t.Fatal(err)
		}
		if err := cl.Create(t.Context(), newContent(oldNamespace, "csi-ceph")); err != nil {
			t.Fatal(err)
		}
		if err := retrySnapshotClasses(t.Context(), cl); err != nil {
			t.Fatal(err)
		}
		requireSecret(t, cl, newSecret)
	})
	t.Run("the class is complete only after its contents", func(t *testing.T) {
		failing := true
		cl := newFakeClient(t, interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*snapv1.VolumeSnapshotContentList); ok && failing {
					return apierrors.NewTooManyRequests("test", 1)
				}
				if _, ok := list.(*unstructured.UnstructuredList); ok && !failing {
					t.Error("a class that is switched already needs no connection")
				}
				return cl.List(ctx, list, opts...)
			},
		}, snapshotClass(), snapshotConnection(), newContent(oldNamespace, "csi-ceph"))
		if err := retrySnapshotClasses(t.Context(), cl); !apierrors.IsTooManyRequests(err) {
			t.Fatalf("error %v", err)
		}
		if got := label(t, cl); got != funcs.LabelValueInProgress {
			t.Fatalf("the label of the class is %q", got)
		}
		failing = false
		if err := retrySnapshotClasses(t.Context(), cl); err != nil {
			t.Fatal(err)
		}
		requireSecret(t, cl, newSecret)
		if got := label(t, cl); got != CephCSIMigratedLabelValueTrue {
			t.Errorf("the label of the class is %q", got)
		}
	})
	t.Run("a secret of this module stays", func(t *testing.T) {
		class := snapshotClass()
		class.Labels = map[string]string{CephCSIMigratedLabel: CephCSIMigratedLabelValueTrue}
		class.Parameters[funcs.CSISnapshotterSecretNameKey], class.Parameters[funcs.CSISnapshotterSecretNamespaceKey] = newSecret, funcs.ModuleNamespace
		cl := newFakeClient(t, interceptor.Funcs{}, class, newContent(funcs.ModuleNamespace, "csi-ceph-secret-for-second"))
		if err := retrySnapshotClasses(t.Context(), cl); err != nil {
			t.Fatal(err)
		}
		requireSecret(t, cl, "csi-ceph-secret-for-second")
	})
}

func TestScheduledHookOnlyListsWithoutWork(t *testing.T) {
	migrated, native := snapshotClass(), snapshotClass()
	migrated.Name, migrated.Labels = "migrated", map[string]string{CephCSIMigratedLabel: CephCSIMigratedLabelValueTrue}
	// The controller makes such a class; another connection may have its clusterID.
	native.Name, native.Parameters = "native", map[string]string{
		funcs.CSISnapshotterSecretNameKey: CSICephSecretPrefix + "second", funcs.CSISnapshotterSecretNamespaceKey: funcs.ModuleNamespace, "clusterID": "id",
	}
	for _, tt := range []struct {
		name    string
		classes []client.Object
		want    []string
	}{
		{"never migrated", []client.Object{native}, []string{"VolumeSnapshotClassList"}},
		{"migrated", []client.Object{native, migrated}, []string{"VolumeSnapshotClassList", "VolumeSnapshotContentList"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			other := func(what string) error { calls = append(calls, what); return errors.New("unexpected " + what) }
			cl := newFakeClient(t, interceptor.Funcs{
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					gvk, err := cl.GroupVersionKindFor(list)
					calls = append(calls, gvk.Kind)
					return errors.Join(err, cl.List(ctx, list, opts...))
				},
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return other("get")
				},
				Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
					return other("update")
				},
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					return other("patch")
				},
			}, append(tt.classes, snapshotConnection())...)
			if err := retrySnapshotClasses(t.Context(), cl); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(calls, tt.want) {
				t.Fatalf("calls %v, want %v", calls, tt.want)
			}
		})
	}
	if err := configRetrySnapshotClasses.Validate(); err != nil {
		t.Fatal(err)
	}
	if configRetrySnapshotClasses.OnBeforeHelm != nil || !configRetrySnapshotClasses.AllowFailure || configRetrySnapshotClasses.Queue == "" {
		t.Error("the scheduled hook can hold up the module")
	}
}

// kube-apiserver keeps a deleted PersistentVolume with its protection finalizer,
// which nothing removes here but the hook.
func TestInterruptedDeletionOnAPIServer(t *testing.T) {
	started, interval := BackupTime, funcs.PVDeletionPollInterval
	funcs.PVDeletionPollInterval = 100 * time.Millisecond
	t.Cleanup(func() { BackupTime, funcs.PVDeletionPollInterval = started, interval })
	env, err := crdtest.Start(crdtest.Options{CRDPaths: []string{"../../../crds", foreignCRDs(t)}, AddToScheme: schemeFuncs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	s := runtime.NewScheme()
	for _, add := range schemeFuncs {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	cluster, err := client.NewWithWatch(env.Config, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	original := volume()
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "data"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: original.Spec.AccessModes, Resources: corev1.VolumeResourceRequirements{Requests: original.Spec.Capacity},
		},
	}
	for _, obj := range []client.Object{&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app"}}, pvc, driver()} {
		if err := cluster.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	original.Spec.ClaimRef = &corev1.ObjectReference{Kind: "PersistentVolumeClaim", Namespace: "app", Name: "data", UID: pvc.UID}
	if err := cluster.Create(t.Context(), original); err != nil {
		t.Fatal(err)
	}

	deleted := false
	interrupted := interceptor.NewClient(cluster, interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if pv, ok := obj.(*corev1.PersistentVolume); ok {
				deleted = true
				// The protection controller puts the finalizer back.
				patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":["kubernetes.io/pv-protection"]}}`))
				if err := cl.Patch(ctx, pv, patch); err != nil {
					return err
				}
			}
			return cl.Delete(ctx, obj, opts...)
		},
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.PersistentVolume); ok && deleted {
				return apierrors.NewInternalError(errors.New("test"))
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	})
	if err := migrateFromCephCSIModule(t.Context(), interrupted); !apierrors.IsInternalError(err) {
		t.Fatalf("error %v", err)
	}
	pv := &corev1.PersistentVolume{}
	get(t, cluster, "pv", pv)
	if pv.DeletionTimestamp == nil {
		t.Fatal("the PersistentVolume is not being deleted, the test proves nothing")
	}

	BackupTime = started.Add(time.Minute)
	if err := migrateFromCephCSIModule(t.Context(), cluster); err != nil {
		t.Fatal(err)
	}
	pv = &corev1.PersistentVolume{}
	get(t, cluster, "pv", pv)
	if pv.DeletionTimestamp != nil || pv.Spec.CSI.VolumeHandle != original.Spec.CSI.VolumeHandle || pv.Spec.CSI.NodeStageSecretRef.Name != newSecret ||
		pv.Spec.PersistentVolumeReclaimPolicy != original.Spec.PersistentVolumeReclaimPolicy || pv.Spec.ClaimRef == nil || pv.Spec.ClaimRef.UID != pvc.UID {
		t.Fatalf("the PersistentVolume is not restored: deleted %v, %+v", pv.DeletionTimestamp, pv.Spec)
	}
}
