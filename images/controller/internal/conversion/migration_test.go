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

package conversion

import (
	"slices"
	"testing"

	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	extfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttest "k8s.io/client-go/testing"
)

func TestRewriteCheckpointRequiresTwoSuccessfulPassesForCurrentCRD(t *testing.T) {
	ctx := t.Context()
	ca := []byte("current-ca")
	gvr := schema.GroupVersionResource{Group: "storage.deckhouse.io", Version: "v1alpha2", Resource: "cephstorageclasses"}
	target := &extv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: gvr.Resource + "." + gvr.Group, UID: "original", Generation: 3},
		Spec: extv1.CustomResourceDefinitionSpec{
			Group: gvr.Group, Names: extv1.CustomResourceDefinitionNames{Plural: gvr.Resource},
			Versions: []extv1.CustomResourceDefinitionVersion{{Name: gvr.Version, Served: true, Storage: true}},
		},
		Status: extv1.CustomResourceDefinitionStatus{StoredVersions: []string{"v1alpha1", "v1alpha2"}},
	}
	crds := extfake.NewSimpleClientset(target).ApiextensionsV1().CustomResourceDefinitions()
	objects := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gvr: "CephStorageClassList",
	})
	failList := false
	objects.PrependReactor("list", gvr.Resource, func(clienttest.Action) (bool, runtime.Object, error) {
		if failList {
			return true, nil, apierrors.NewServiceUnavailable("test list failure")
		}
		return false, nil, nil
	})

	m := migrator{crds: crds, objects: objects, firstPass: make(map[string]string)}
	checkPass := func(wantErr bool, wantLists int, wantCheckpoint string) {
		t.Helper()
		err := m.reconcileCRD(ctx, target.Name, ca)
		if (err != nil) != wantErr {
			t.Fatalf("reconcile error = %v, want error: %v", err, wantErr)
		}
		if got := len(objects.Actions()); got != wantLists {
			t.Fatalf("resource actions = %d, want %d", got, wantLists)
		}
		current, err := crds.Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := current.Annotations[rewriteAnnotation]; got != wantCheckpoint {
			t.Fatalf("checkpoint = %q, want %q", got, wantCheckpoint)
		}
		if !slices.Equal(current.Status.StoredVersions, target.Status.StoredVersions) {
			t.Fatalf("storedVersions changed: %v", current.Status.StoredVersions)
		}
	}

	if err := patchConversion(ctx, crds, target, []byte("old-ca")); err != nil {
		t.Fatal(err)
	}
	checkPass(true, 0, "")
	if err := patchConversion(ctx, crds, target, ca); err != nil {
		t.Fatal(err)
	}
	checkPass(false, 2, "")

	// A new leader cannot reuse the previous leader's first pass.
	m.firstPass = make(map[string]string)
	checkPass(false, 4, "")
	failList = true
	checkPass(true, 5, "")
	failList = false
	checkPass(false, 7, "")
	checkPass(false, 9, "original:3")
	checkPass(false, 9, "original:3")

	current, err := crds.Get(ctx, target.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	current.Generation++
	if _, err := crds.Update(ctx, current, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	checkPass(false, 11, "original:3")
	checkPass(false, 13, "original:4")

	current.UID = "replacement"
	current.Annotations[rewriteAnnotation] = "original:4"
	if err := crds.Delete(ctx, target.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := crds.Create(ctx, current, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	checkPass(false, 15, "original:4")
	checkPass(false, 17, "replacement:4")
}

func TestRewriteSendsNoCredentials(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "storage.deckhouse.io", Version: "v1alpha2", Resource: "cephclusterconnections"}
	conn := object(t, newVersion, connections, "ceph", `{"clusterID":"id","monitors":["10.0.0.1:6789"],"userID":"admin","userKey":"`+testUserKey+`"}`)
	conn.SetUID("conn-uid")
	conn.SetResourceVersion("7")
	objects := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gvr: "CephClusterConnectionList",
	}, conn)
	crd := &extv1.CustomResourceDefinition{Spec: extv1.CustomResourceDefinitionSpec{
		Group: gvr.Group, Names: extv1.CustomResourceDefinitionNames{Plural: gvr.Resource},
	}}
	if err := (&migrator{objects: objects}).rewrite(t.Context(), crd); err != nil {
		t.Fatal(err)
	}
	patches := 0
	for _, action := range objects.Actions() {
		patch, ok := action.(clienttest.PatchAction)
		if !ok {
			continue
		}
		patches++
		if got, want := string(patch.GetPatch()), `{"metadata":{"resourceVersion":"7","uid":"conn-uid"}}`; got != want {
			t.Fatalf("patch = %s, want %s", got, want)
		}
	}
	if patches != 1 {
		t.Fatalf("patches = %d, want 1", patches)
	}
}
