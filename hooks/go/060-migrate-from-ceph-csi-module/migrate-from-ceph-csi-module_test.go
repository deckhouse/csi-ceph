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
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	snapv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	"github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/api/v1alpha2"
	oldApi "github.com/deckhouse/csi-ceph/hooks/go/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/hooks/go/funcs"
	"github.com/deckhouse/sds-common-lib/crdtest"
)

const (
	testUserKey      = "AQDtestTESTtestTESTtestTESTtestTESTtest=="
	otherUserKey     = "AQDotherOTHERotherOTHERotherOTHERother=="
	newSecret        = "csi-ceph-secret-for-ceph"
	oldNamespace     = "d8-ceph-csi"
	storageGroup     = "storage.deckhouse.io"
	rbdClassName     = "ceph-rbd"
	cephFSClassName  = "ceph-fs"
	defaultClassName = "ceph-default"
)

var schemeFuncs = []func(*runtime.Scheme) error{
	scheme.AddToScheme, extv1.AddToScheme, snapv1.AddToScheme, oldApi.AddToScheme, v1alpha1.AddToScheme, v1alpha2.AddToScheme,
}

// A cluster that moves from the ceph-csi module has the CRDs without the
// conversion webhook, because the controller is not there yet. The resources
// have to be stored with every field, and a repeated run must change nothing.
func TestMigrationWithoutConversionWebhook(t *testing.T) {
	// An earlier release left the CRDs without conversion.
	t.Run("no conversion strategy", func(t *testing.T) { checkMigration(t, false) })
	t.Run("conversion strategy of a new cluster", func(t *testing.T) { checkMigration(t, true) })
}

func checkMigration(t *testing.T, shippedConversion bool) {
	env, err := crdtest.Start(crdtest.Options{CRDPaths: []string{"../../../crds", foreignCRDs(t)}, AddToScheme: schemeFuncs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	ctx := t.Context()
	cl := env.Client
	if shippedConversion {
		useShippedConversion(t, cl)
	}

	existing := &v1alpha2.CephStorageClass{
		ObjectMeta: metav1.ObjectMeta{Name: cephFSClassName},
		Spec: v1alpha2.CephStorageClassSpec{
			StorageConnectionName: "ceph", ReclaimPolicy: "Retain", Type: v1alpha2.CephStorageClassTypeCephFS,
			CephFS: &v1alpha2.CephStorageClassCephFS{FSName: "existing"},
		},
	}
	original := volume()
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "data"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: original.Spec.AccessModes, Resources: corev1.VolumeResourceRequirements{Requests: original.Spec.Capacity},
		},
	}
	for _, obj := range []client.Object{&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app"}}, pvc} {
		if err := cl.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	original.Spec.ClaimRef = &corev1.ObjectReference{Kind: "PersistentVolumeClaim", Namespace: "app", Name: "data", UID: pvc.UID}
	for _, obj := range []client.Object{driver(), original, snapshotClass(), existing} {
		if err := cl.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}

	if err := migrateFromCephCSIModule(ctx, cl); err != nil {
		t.Fatal(err)
	}

	connection := &v1alpha2.CephClusterConnection{}
	get(t, cl, "ceph", connection)
	if !reflect.DeepEqual(connection.Spec, v1alpha2.CephClusterConnectionSpec{
		ClusterID: "id", Monitors: []string{"10.0.0.1:6789"}, UserID: "admin", UserKey: testUserKey,
		CephFS: &v1alpha2.CephClusterConnectionSpecCephFS{SubvolumeGroup: "csi"},
	}) || connection.Labels[CephCSIMigratedLabel] != CephCSIMigratedLabelValueTrue {
		t.Fatal("the CephClusterConnection does not match the CephCSIDriver")
	}
	classes := map[string]v1alpha2.CephStorageClassSpec{
		rbdClassName: {
			StorageConnectionName: "ceph", ReclaimPolicy: "Retain", Type: v1alpha2.CephStorageClassTypeRBD, Pool: "pool", FSType: "xfs",
		},
		defaultClassName: {
			StorageConnectionName: "ceph", ReclaimPolicy: "Delete", Type: v1alpha2.CephStorageClassTypeRBD, Pool: "pool",
		},
		cephFSClassName: existing.Spec,
	}
	versions := map[string]string{"ceph": connection.ResourceVersion}
	for name, want := range classes {
		class := &v1alpha2.CephStorageClass{}
		get(t, cl, name, class)
		if !reflect.DeepEqual(class.Spec, want) {
			t.Errorf("%s: spec %+v, want %+v", name, class.Spec, want)
		}
		versions[name] = class.ResourceVersion
	}
	class := &v1alpha2.CephStorageClass{}
	get(t, cl, rbdClassName, class)
	if class.Labels[MountOptionsLabelKey] != "noatime" || class.Labels[AllowVolumeExpansionLabelKey] != "false" {
		t.Errorf("labels of %s: %v", rbdClassName, class.Labels)
	}

	pv := &corev1.PersistentVolume{}
	get(t, cl, "pv", pv)
	if ref := pv.Spec.CSI.NodeStageSecretRef; ref.Name != newSecret || ref.Namespace != funcs.ModuleNamespace || pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
		t.Errorf("the PersistentVolume uses %v and has the reclaim policy %s", ref, pv.Spec.PersistentVolumeReclaimPolicy)
	}
	versions["pv"] = pv.ResourceVersion
	vsClass := &snapv1.VolumeSnapshotClass{}
	get(t, cl, "snapshots", vsClass)
	if vsClass.Parameters[funcs.CSISnapshotterSecretNameKey] != newSecret {
		t.Errorf("the VolumeSnapshotClass uses %v", vsClass.Parameters)
	}

	// The hook stopped before it marked the driver, and starts over.
	migrated := &oldApi.CephCSIDriver{}
	get(t, cl, "ceph", migrated)
	if migrated.Labels[CephCSIMigratedLabel] != CephCSIMigratedLabelValueTrue {
		t.Fatal("the CephCSIDriver is not marked as migrated")
	}
	migrated.Labels = nil
	if err := cl.Update(ctx, migrated); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := migrateFromCephCSIModule(ctx, cl); err != nil {
			t.Fatal(err)
		}
	}
	got := map[string]string{}
	get(t, cl, "ceph", connection)
	got["ceph"] = connection.ResourceVersion
	for name := range classes {
		get(t, cl, name, class)
		got[name] = class.ResourceVersion
	}
	get(t, cl, "pv", pv)
	got["pv"] = pv.ResourceVersion
	if !reflect.DeepEqual(got, versions) {
		t.Errorf("a repeated run changed the resources: %v, want %v", got, versions)
	}
	list := &v1alpha2.CephStorageClassList{}
	if err := cl.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != len(classes) {
		t.Errorf("%d classes, want %d", len(list.Items), len(classes))
	}
}

// useShippedConversion sets spec.conversion of crds/, which envtest removes.
func useShippedConversion(t *testing.T, cl client.Client) {
	t.Helper()
	for _, plural := range []string{"cephclusterconnections", "cephstorageclasses"} {
		raw, err := os.ReadFile(filepath.Join("../../../crds", storageGroup+"_"+plural+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		var shipped extv1.CustomResourceDefinition
		if err := yaml.Unmarshal(raw, &shipped); err != nil {
			t.Fatal(err)
		}
		if shipped.Spec.Conversion == nil || shipped.Spec.Conversion.Strategy != extv1.WebhookConverter {
			t.Fatalf("%s has no conversion webhook in crds/", plural)
		}
		crd := &extv1.CustomResourceDefinition{}
		get(t, cl, plural+"."+storageGroup, crd)
		crd.Spec.Conversion = shipped.Spec.Conversion
		if err := cl.Update(t.Context(), crd); err != nil {
			t.Fatal(err)
		}
		err = wait.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
			old := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": storageGroup + "/v1alpha1", "kind": shipped.Spec.Names.Kind, "metadata": map[string]any{"name": "probe"},
				"spec": map[string]any{
					"clusterID": "id", "monitors": []any{}, "userID": "admin", "userKey": testUserKey,
				},
			}}
			if shipped.Spec.Names.Kind == funcs.CephStorageClassKind {
				old.Object["spec"] = map[string]any{
					"clusterConnectionName": "ceph", "reclaimPolicy": "Delete", "type": "RBD", "rbd": map[string]any{"pool": "pool"},
				}
			}
			err := cl.Create(ctx, old, client.DryRunAll)
			return err != nil && strings.Contains(err.Error(), "conversion webhook"), nil
		})
		if err != nil {
			t.Fatalf("waiting for the conversion of %s: %v", plural, err)
		}
	}
}

func TestFailedReadChangesNothing(t *testing.T) {
	unavailable := apierrors.NewInternalError(errors.New("conversion webhook for storage.deckhouse.io/v1alpha1 failed"))
	timeout := apierrors.NewTimeoutError("request did not complete within the allotted timeout", 1)
	forbidden := apierrors.NewForbidden(schema.GroupResource{Group: storageGroup, Resource: "cephstorageclasses"}, "", errors.New("test"))
	for name, tt := range map[string]struct {
		kind string
		err  error
	}{
		"connection, conversion failed": {funcs.CephClusterConnectionKind, unavailable},
		"class, conversion failed":      {funcs.CephStorageClassKind, unavailable},
		"class, timeout":                {funcs.CephStorageClassKind, timeout},
		"class, another error":          {funcs.CephStorageClassKind, forbidden},
	} {
		t.Run(name, func(t *testing.T) {
			csi := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
				Namespace: funcs.ModuleNamespace, Name: "csi-controller-rbd", Labels: map[string]string{"app": "csi-controller"},
			}}
			cl := newFakeClient(t, interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == tt.kind {
						return tt.err
					}
					return cl.Get(ctx, key, obj, opts...)
				},
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					t.Error("unexpected create")
					return nil
				},
				Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
					t.Error("unexpected update")
					return nil
				},
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					t.Error("unexpected patch")
					return nil
				},
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					t.Error("unexpected delete")
					return nil
				},
			}, driver(), volume(), snapshotClass(), csi)
			if err := migrateFromCephCSIModule(t.Context(), cl); apierrors.ReasonForError(err) != apierrors.ReasonForError(tt.err) {
				t.Fatalf("error %v, want %v", err, tt.err)
			}
		})
	}
}

// A module that has nothing left to migrate must not read the resources that
// may need the webhook: Helm would never bring the controller back.
func TestNothingToMigrateNeedsNoConversion(t *testing.T) {
	done, class := driver(), snapshotClass()
	done.Labels = map[string]string{CephCSIMigratedLabel: CephCSIMigratedLabelValueTrue}
	class.Labels = map[string]string{CephCSIMigratedLabel: CephCSIMigratedLabelValueTrue}
	cl := newFakeClient(t, interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			// A run may have to undo the pause of an earlier one, and asks for the
			// CSI controllers.
			if _, ok := obj.(*appsv1.Deployment); !ok {
				t.Errorf("unexpected get of %T %s", obj, key.Name)
			}
			return apierrors.NewNotFound(schema.GroupResource{Resource: "deployments"}, key.Name)
		},
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if u, ok := list.(*unstructured.UnstructuredList); ok {
				t.Errorf("unexpected list of %s", u.GetKind())
			}
			return cl.List(ctx, list, opts...)
		},
	}, done, class)
	if err := migrateFromCephCSIModule(t.Context(), cl); err != nil {
		t.Fatal(err)
	}
}

// The message is dropped whatever it says: the key may be quoted in any form.
func TestCreateErrorDoesNotCarryTheUserKey(t *testing.T) {
	cl := newFakeClient(t, interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return apierrors.NewBadRequest("spec.userKey: Invalid value: " + testUserKey)
		},
	}, driver())
	err := migrateFromCephCSIModule(t.Context(), cl)
	if err == nil || strings.Contains(err.Error(), "Invalid value") {
		t.Fatal("the error is lost or carries the message")
	}
	if !apierrors.IsBadRequest(err) || !strings.Contains(err.Error(), "CephClusterConnection ceph") {
		t.Fatalf("the error does not tell the object and the reason: %v", err)
	}
}

func driver() *oldApi.CephCSIDriver {
	expand, fixed := true, false
	return &oldApi.CephCSIDriver{
		ObjectMeta: metav1.ObjectMeta{Name: "ceph"},
		Spec: oldApi.CephCSIDriverSpec{
			ClusterID: "id", UserID: "admin", UserKey: testUserKey, Monitors: []string{"10.0.0.1:6789"},
			RBD: &oldApi.RBDConfig{StorageClasses: []oldApi.RBDStorageClass{
				{NamePostfix: "rbd", Pool: "pool", ReclaimPolicy: "Retain", AllowVolumeExpansion: &fixed, DefaultFSType: "xfs", MountOptions: []string{"noatime"}},
				{NamePostfix: "default", Pool: "pool", ReclaimPolicy: "Delete", AllowVolumeExpansion: &expand},
			}},
			CephFS: &oldApi.CephFSConfig{SubvolumeGroup: "csi", StorageClasses: []oldApi.CephFSStorageClass{
				{NamePostfix: "fs", FsName: "cephfs", ReclaimPolicy: "Delete"},
			}},
		},
	}
}

func volume() *corev1.PersistentVolume {
	secret := &corev1.SecretReference{Name: "csi-ceph", Namespace: oldNamespace}
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv", Annotations: map[string]string{"pv.kubernetes.io/provisioned-by": "rbd.csi.ceph.com"}},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:                      corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
			StorageClassName:              rbdClassName,
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
				Driver: "rbd.csi.ceph.com", VolumeHandle: "handle", NodeStageSecretRef: secret, ControllerExpandSecretRef: secret,
			}},
		},
	}
}

func snapshotClass() *snapv1.VolumeSnapshotClass {
	return &snapv1.VolumeSnapshotClass{
		ObjectMeta: metav1.ObjectMeta{Name: "snapshots"}, Driver: "rbd.csi.ceph.com", DeletionPolicy: snapv1.VolumeSnapshotContentDelete,
		Parameters: map[string]string{funcs.CSISnapshotterSecretNameKey: "csi-ceph", funcs.CSISnapshotterSecretNamespaceKey: oldNamespace},
	}
}

func newFakeClient(t *testing.T, calls interceptor.Funcs, objects ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range schemeFuncs {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).WithInterceptorFuncs(calls).Build()
}

// foreignCRDs writes the CRDs of other modules the hook works with.
func foreignCRDs(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	preserve := true
	for _, r := range []struct{ group, version, plural, kind string }{
		{"deckhouse.io", "v1alpha1", "cephcsidrivers", "CephCSIDriver"},
		{"snapshot.storage.k8s.io", "v1", "volumesnapshotclasses", "VolumeSnapshotClass"},
		{"snapshot.storage.k8s.io", "v1", "volumesnapshotcontents", "VolumeSnapshotContent"},
	} {
		crd := extv1.CustomResourceDefinition{
			TypeMeta: metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "CustomResourceDefinition"},
			ObjectMeta: metav1.ObjectMeta{
				Name:        r.plural + "." + r.group,
				Annotations: map[string]string{"api-approved.kubernetes.io": "unapproved, test"},
			},
			Spec: extv1.CustomResourceDefinitionSpec{
				Group: r.group, Scope: extv1.ClusterScoped,
				Names: extv1.CustomResourceDefinitionNames{Plural: r.plural, Singular: strings.ToLower(r.kind), Kind: r.kind, ListKind: r.kind + "List"},
				Versions: []extv1.CustomResourceDefinitionVersion{{
					Name: r.version, Served: true, Storage: true,
					Schema: &extv1.CustomResourceValidation{OpenAPIV3Schema: &extv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}},
				}},
			},
		}
		raw, err := yaml.Marshal(crd)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, r.plural+".yaml"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func get(t *testing.T, cl client.Client, name string, obj client.Object) {
	t.Helper()
	if err := cl.Get(t.Context(), client.ObjectKey{Name: name}, obj); err != nil {
		t.Fatalf("get %T %s: %s", obj, name, apierrors.ReasonForError(err))
	}
}
