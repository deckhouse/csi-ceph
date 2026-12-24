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
	"encoding/pem"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	extclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/typed/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	"github.com/deckhouse/csi-ceph/api/v1alpha2"
	"github.com/deckhouse/csi-ceph/hooks/go/consts"
	"github.com/deckhouse/sds-common-lib/conversion"
	"github.com/deckhouse/sds-common-lib/crdtest"
)

const (
	classFinalizer      = "storage.deckhouse.io/ceph-storage-class-controller"
	connectionFinalizer = "storage.deckhouse.io/ceph-cluster-connection-controller"
)

// TestVendorFinalizersRemovedWithoutDroppingForeignOnes pins that module
// uninstall releases the finalizers every csi-ceph controller installs -
// including on CephStorageClass, CephClusterAuthentication and legacy
// VolumeSnapshotClasses, which CRGVKsForFinalizerRemoval did not cover
// before this test was added - while
// leaving any finalizer that belongs to something else untouched.
func TestVendorFinalizersRemovedWithoutDroppingForeignOnes(t *testing.T) {
	for _, stored := range []string{"v1alpha1", "v1alpha2"} {
		t.Run(stored, func(t *testing.T) { checkVendorFinalizers(t, stored) })
	}
}

func checkVendorFinalizers(t *testing.T, stored string) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, storagev1.AddToScheme, extv1.AddToScheme} {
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
	unstructuredCR := func(version, kind, name, finalizer string) *unstructured.Unstructured {
		return unstructuredObj(schema.GroupVersionKind{Group: "storage.deckhouse.io", Version: version, Kind: kind}, name, finalizer)
	}

	cephClusterConnection := unstructuredCR(stored, "CephClusterConnection", "connection", "storage.deckhouse.io/ceph-cluster-connection-controller")
	cephStorageClass := unstructuredCR(stored, "CephStorageClass", "class", "storage.deckhouse.io/ceph-storage-class-controller")
	cephClusterAuthentication := unstructuredCR("v1alpha1", "CephClusterAuthentication", "auth", "storage.deckhouse.io/ceph-cluster-authentication-controller")
	volumeSnapshotClass := unstructuredObj(schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotClass"}, "class", "storage.deckhouse.io/ceph-storage-class-controller")

	sc := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "class", Finalizers: []string{"storage.deckhouse.io/ceph-storage-class-controller", foreign}},
		Provisioner: "rbd.csi.ceph.com",
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "d8-csi-ceph", Finalizers: []string{"storage.deckhouse.io/ceph-cluster-connection-controller", foreign}}}
	configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config", Namespace: "d8-csi-ceph", Finalizers: []string{"storage.deckhouse.io/ceph-cluster-connection-controller", foreign}}}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		secret, configMap, sc, cephClusterConnection, cephStorageClass, cephClusterAuthentication, volumeSnapshotClass,
		rewrittenCRD("cephclusterconnections", stored), rewrittenCRD("cephstorageclasses", stored),
	).Build()

	if err := requireCompletedRewrite(ctx, cl); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(ctx, cl); err != nil {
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

func TestShutdownPreflightKeepsConversionUntilRewriteCompletes(t *testing.T) {
	for _, tt := range []struct {
		plural, kind, finalizer string
		spec                    map[string]any
		convert                 func(spec map[string]any)
	}{
		{
			plural: "cephclusterconnections", kind: "CephClusterConnection", finalizer: connectionFinalizer,
			spec: map[string]any{
				"clusterID": "ceph", "monitors": []any{"10.0.0.1:6789"}, "userID": "admin", "userKey": "test-user-key",
			},
			convert: func(map[string]any) {},
		},
		{
			plural: "cephstorageclasses", kind: "CephStorageClass", finalizer: classFinalizer,
			spec: map[string]any{
				"clusterConnectionName": "ceph", "reclaimPolicy": "Delete", "type": "RBD", "rbd": map[string]any{"pool": "rbd"},
			},
			convert: func(spec map[string]any) {
				spec["storageConnectionName"], spec["pool"] = spec["clusterConnectionName"], "rbd"
				delete(spec, "clusterConnectionName")
				delete(spec, "rbd")
			},
		},
	} {
		t.Run(tt.kind, func(t *testing.T) { checkShutdown(t, tt.plural, tt.kind, tt.finalizer, tt.spec, tt.convert) })
	}
}

func checkShutdown(t *testing.T, plural, kind, finalizer string, spec map[string]any, convert func(map[string]any)) {
	file := "storage.deckhouse.io_" + plural + ".yaml"
	raw, err := os.ReadFile(filepath.Join("../../../crds", file))
	if err != nil {
		t.Fatal(err)
	}
	var baseline extv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &baseline); err != nil {
		t.Fatal(err)
	}
	for i := range baseline.Spec.Versions {
		baseline.Spec.Versions[i].Storage = baseline.Spec.Versions[i].Name == "v1alpha1"
	}
	raw, err = yaml.Marshal(baseline)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, file), raw, 0600); err != nil {
		t.Fatal(err)
	}
	env, err := crdtest.Start(crdtest.Options{
		CRDPaths: []string{dir}, AddToScheme: []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, extv1.AddToScheme},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	ctx := t.Context()
	api := dynamic.NewForConfigOrDie(env.Config)
	gvr := schema.GroupVersionResource{Group: "storage.deckhouse.io", Version: "v1alpha1", Resource: plural}
	legacy := api.Resource(gvr)
	gvr.Version = v1alpha2.APIVersion
	const name = "legacy-object"
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "storage.deckhouse.io/v1alpha1", "kind": kind,
		"metadata": map[string]any{"name": name, "finalizers": []any{finalizer}},
		"spec":     spec,
	}}
	crds := extclient.NewForConfigOrDie(env.Config).CustomResourceDefinitions()
	const offline = "https://127.0.0.1:1/convert"
	setStorage := func(version, url string, ca []byte) {
		t.Helper()
		crd, err := crds.Get(ctx, baseline.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range crd.Spec.Versions {
			crd.Spec.Versions[i].Storage = crd.Spec.Versions[i].Name == version
		}
		crd.Spec.Conversion = &extv1.CustomResourceConversion{Strategy: extv1.WebhookConverter, Webhook: &extv1.WebhookConversion{
			ClientConfig: &extv1.WebhookClientConfig{URL: &url, CABundle: ca}, ConversionReviewVersions: []string{"v1"},
		}}
		if _, err := crds.Update(ctx, crd, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	waitGate := func(what, message string) {
		t.Helper()
		var last error
		err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
			last = requireCompletedRewrite(ctx, env.Client)
			return last != nil && strings.Contains(last.Error(), message) && strings.Contains(last.Error(), baseline.Name), nil
		})
		if err != nil {
			t.Fatalf("%s: got %v, want an error with %q", what, last, message)
		}
	}

	// The storage has changed, but the new controller never started.
	setStorage(v1alpha2.APIVersion, offline, nil)
	crd, err := crds.Get(ctx, baseline.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(crd.Status.StoredVersions, []string{"v1alpha1", "v1alpha2"}) || crd.Annotations[v1alpha2.StorageRewriteAnnotation] != "" {
		t.Fatalf("storedVersions = %v, annotations = %v", crd.Status.StoredVersions, crd.Annotations)
	}
	if err := requireCompletedRewrite(ctx, env.Client); err != nil {
		t.Fatalf("disable must be allowed without objects: %v", err)
	}

	setStorage("v1alpha1", offline, nil)
	var createErr error
	err = wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
		_, createErr = legacy.Create(ctx, obj, metav1.CreateOptions{})
		return createErr == nil, nil
	})
	if err != nil {
		t.Fatalf("store a v1alpha1 object: %v", createErr)
	}
	if err := requireCompletedRewrite(ctx, env.Client); err != nil {
		t.Fatalf("transition release should allow module disable: %v", err)
	}

	server := httptest.NewTLSServer(conversion.Handler{
		{Kind: schema.GroupKind{Group: gvr.Group, Kind: kind}, From: "v1alpha1", To: "v1alpha2"}: func(fields map[string]any) error {
			convert(fields["spec"].(map[string]any))
			return nil
		},
	})
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	setStorage(v1alpha2.APIVersion, server.URL+conversion.Path, ca)
	waitGate("a stored v1alpha1 object", "objects exist")
	setStorage(v1alpha2.APIVersion, offline, nil)
	waitGate("a failed list", "listing its objects in v1alpha2 failed")
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "backend", Namespace: consts.ModuleNamespace, Finalizers: []string{connectionFinalizer},
	}}
	if err := env.Client.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: consts.ModuleNamespace}}); err != nil {
		t.Fatal(err)
	}
	if err := env.Client.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(ctx, env.Client); err == nil {
		t.Fatal("offline conversion failure must not be reported as successful cleanup")
	}
	remaining, err := legacy.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining.GetFinalizers()) != 1 {
		t.Fatal("the legacy object changed despite the failed cleanup")
	}
	if err := env.Client.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
		t.Fatal(err)
	}
	if len(secret.Finalizers) != 0 {
		t.Fatal("a failed custom resource list must not stop the rest of the cleanup")
	}

	// Rewrite the object, record the checkpoint and take the webhook away for
	// good, as Helm does: the finalizer must come off without conversion.
	current := api.Resource(gvr)
	setStorage(v1alpha2.APIVersion, server.URL+conversion.Path, ca)
	eventually(t, "rewrite the object", func(ctx context.Context) error {
		_, err := current.Patch(ctx, name, types.MergePatchType, []byte(`{}`), metav1.PatchOptions{})
		return err
	})
	setStorage(v1alpha2.APIVersion, offline, nil)
	eventually(t, "read the rewritten object without conversion", func(ctx context.Context) error {
		_, err := current.Get(ctx, name, metav1.GetOptions{})
		return err
	})
	if crd, err = crds.Get(ctx, baseline.Name, metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	crd.Annotations = map[string]string{v1alpha2.StorageRewriteAnnotation: fmt.Sprintf("%s:%d", crd.UID, crd.Generation)}
	if _, err := crds.Update(ctx, crd, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := requireCompletedRewrite(ctx, env.Client); err != nil {
		t.Fatalf("a completed rewrite must allow module disable: %v", err)
	}
	if err := cleanup(ctx, env.Client); err != nil {
		t.Fatalf("clean a v1alpha2 object without conversion: %v", err)
	}
	if err := current.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := current.Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the object is not deleted after the module is gone: %v", err)
	}
}

func eventually(t *testing.T, what string, attempt func(context.Context) error) {
	t.Helper()
	var last error
	err := wait.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
		last = attempt(ctx)
		return last == nil, nil
	})
	if err != nil {
		t.Fatalf("%s: %v", what, last)
	}
}

func rewrittenCRD(plural, stored string) *extv1.CustomResourceDefinition {
	return &extv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name: plural + ".storage.deckhouse.io", UID: "test-crd", Generation: 2,
			Annotations: map[string]string{v1alpha2.StorageRewriteAnnotation: "test-crd:2"},
		},
		Spec: extv1.CustomResourceDefinitionSpec{Versions: []extv1.CustomResourceDefinitionVersion{
			{Name: "v1alpha1", Served: true, Storage: stored == "v1alpha1"},
			{Name: "v1alpha2", Served: true, Storage: stored == "v1alpha2"},
		}},
		Status: extv1.CustomResourceDefinitionStatus{StoredVersions: []string{"v1alpha1", stored}},
	}
}

func TestShutdownWithoutCRDs(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, extv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()
	if err := requireCompletedRewrite(t.Context(), cl); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(t.Context(), cl); err != nil {
		t.Fatal(err)
	}
}

// The watch cache of some kube-apiserver versions misses objects it could not
// convert, so only a LIST at an exact revision can show that none exist.
func TestShutdownPreflightDoesNotTrustWatchCache(t *testing.T) {
	const revision = "42"
	for _, tt := range []struct {
		name   string
		stored bool
		exact  []error
		want   string
	}{
		{name: "hidden object", stored: true, want: "objects exist"},
		{name: "hidden object without the webhook", exact: []error{errors.New("conversion webhook failed")}, want: "listing its objects"},
		{name: "deleted object"},
		{name: "expired revision", stored: true, exact: []error{apierrors.NewResourceExpired("compacted")}, want: "objects exist"},
		{name: "expired revision without objects", exact: []error{apierrors.NewResourceExpired("compacted")}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := extv1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			crd := &extv1.CustomResourceDefinition{
				ObjectMeta: metav1.ObjectMeta{Name: "cephstorageclasses.storage.deckhouse.io", UID: "test-crd", Generation: 3},
				Spec: extv1.CustomResourceDefinitionSpec{Versions: []extv1.CustomResourceDefinitionVersion{
					{Name: "v1alpha1", Served: true},
					{Name: "v1alpha2", Served: true, Storage: true},
				}},
				Status: extv1.CustomResourceDefinitionStatus{StoredVersions: []string{"v1alpha1", "v1alpha2"}},
			}
			failures := tt.exact
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(crd).WithInterceptorFuncs(interceptor.Funcs{
				List: func(_ context.Context, _ client.WithWatch, out client.ObjectList, options ...client.ListOption) error {
					opts := (&client.ListOptions{}).ApplyOptions(options).AsListOptions()
					list := out.(*unstructured.UnstructuredList)
					list.SetResourceVersion(revision)
					exists := !tt.stored // the cache shows the opposite of etcd
					if opts.ResourceVersionMatch == metav1.ResourceVersionMatchExact {
						if opts.ResourceVersion != revision {
							t.Errorf("list at revision %q, want %q", opts.ResourceVersion, revision)
						}
						if len(failures) != 0 {
							err := failures[0]
							failures = failures[1:]
							return err
						}
						exists = tt.stored
					}
					if exists {
						list.Items = make([]unstructured.Unstructured, 1)
					}
					return nil
				},
			}).Build()
			err := requireCompletedRewrite(t.Context(), cl)
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("got %v, want an error with %q", err, tt.want)
			}
		})
	}
}
