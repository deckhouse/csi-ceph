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
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"

	"github.com/deckhouse/sds-common-lib/conversion"
	"github.com/deckhouse/sds-common-lib/crdtest"
	"github.com/deckhouse/sds-common-lib/modulehooks"
)

const (
	classes     = "cephstorageclasses"
	connections = "cephclusterconnections"

	readyStatus = `{"phase":"Created","reason":"done","observedGeneration":1,"conditions":[{"type":"Ready","status":"True","reason":"Reconciled","message":"done","lastTransitionTime":"2026-12-01T00:00:00Z","observedGeneration":1}]%s}`
	capacity    = `,"capacity":{"pool":"p","size":"100Gi","used":"10Gi","freeOnDisk":"90Gi","updatedAt":"2026-12-01T00:00:00Z","imagesInTrash":2}`
	failed      = `{"phase":"Failed","reason":"broken","conditions":[{"type":"Ready","status":"False","reason":"Unreachable","message":"broken","lastTransitionTime":"2026-12-01T00:00:00Z"}]}`
	unknown     = `{"reason":"wait","conditions":[{"type":"Ready","status":"Unknown","reason":"Pending","message":"wait","lastTransitionTime":"2026-12-01T00:00:00Z"}]}`
	oldStatus   = `{"phase":"Created","reason":"written before conditions"}`
)

type storedObject struct {
	resource, name, spec, status string
	// lax objects are stored while the v1alpha1 schema has no validation.
	lax bool
	// want is the v1alpha2 spec.
	want        string
	annotations []string
}

var storedObjects = []storedObject{
	{
		resource: classes, name: "rbd-elastic", status: status(capacity),
		spec:        `{"clusterConnectionName":"ec","reclaimPolicy":"Delete","type":"RBD","rbd":{"defaultFSType":"ext4","pool":"p"}}`,
		want:        `{"storageConnectionName":"ec","reclaimPolicy":"Delete","type":"RBD","fsType":"ext4","pool":"p"}`,
		annotations: []string{legacyConnection},
	},
	{
		resource: classes, name: "cephfs-elastic", status: status(""),
		spec:        `{"clusterConnectionName":"ec","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"}}`,
		want:        `{"storageConnectionName":"ec","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"}}`,
		annotations: []string{legacyConnection},
	},
	{
		resource: classes, name: "rbd-canonical", status: unknown,
		spec: `{"storageConnectionName":"ceph","reclaimPolicy":"Retain","type":"RBD","rbd":{"defaultFSType":"xfs","pool":"p"},"cephFS":{"fsName":""}}`,
		want: `{"storageConnectionName":"ceph","reclaimPolicy":"Retain","type":"RBD","fsType":"xfs","pool":"p","cephFS":{"fsName":""}}`,
	},
	{
		resource: classes, name: "rbd-empty-fs", status: failed,
		spec: `{"storageConnectionName":"ceph","reclaimPolicy":"Retain","type":"RBD","rbd":{"defaultFSType":"","pool":"p"},"cephFS":{}}`,
		want: `{"storageConnectionName":"ceph","reclaimPolicy":"Retain","type":"RBD","fsType":"","pool":"p","cephFS":{}}`,
	},
	{
		resource: classes, name: "cephfs-empty-rbd", status: oldStatus,
		spec:        `{"clusterConnectionName":"ceph","clusterAuthenticationName":"auth","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"},"rbd":{}}`,
		want:        `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"}}`,
		annotations: []string{legacyConnection, legacyClusterAuthenticationName, legacyRBD, legacyStatus},
	},
	{
		resource: classes, name: "cephfs-with-pool", lax: true, status: status(""),
		spec:        `{"clusterConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"},"rbd":{"pool":"p","defaultFSType":"xfs"}}`,
		want:        `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"}}`,
		annotations: []string{legacyConnection, legacyRBD},
	},
	{
		resource: classes, name: "rbd-unlisted-fs", lax: true, status: status(""),
		spec: `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","rbd":{"defaultFSType":"ext3","pool":"p"}}`,
		want: `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","fsType":"ext3","pool":"p"}`,
	},
	{
		resource: classes, name: "rbd-without-rbd", lax: true, status: failed,
		spec:        `{"clusterConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD"}`,
		want:        `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD"}`,
		annotations: []string{legacyConnection},
	},
	{
		resource: classes, name: "both-connections", lax: true, status: status(""),
		spec:        `{"storageConnectionName":"new","clusterConnectionName":"old","reclaimPolicy":"Delete","type":"RBD","rbd":{"pool":"p"}}`,
		want:        `{"storageConnectionName":"new","reclaimPolicy":"Delete","type":"RBD","fsType":"ext4","pool":"p"}`,
		annotations: []string{legacyConnection},
	},
	{
		resource: classes, name: "empty-connection", lax: true, status: failed,
		spec:        `{"clusterConnectionName":"","reclaimPolicy":"Delete","type":"RBD","rbd":{"pool":"p"}}`,
		want:        `{"storageConnectionName":"","reclaimPolicy":"Delete","type":"RBD","fsType":"ext4","pool":"p"}`,
		annotations: []string{legacyConnection},
	},
	{
		resource: connections, name: "connection", status: status(""),
		spec: `{"clusterID":"id","monitors":["10.0.0.1:6789"],"userID":"admin","userKey":"` + testUserKey + `","cephFS":{"subvolumeGroup":"csi"}}`,
		want: `{"clusterID":"id","monitors":["10.0.0.1:6789"],"userID":"admin","userKey":"` + testUserKey + `","cephFS":{"subvolumeGroup":"csi"}}`,
	},
	{
		resource: connections, name: "connection-old-status", status: oldStatus,
		spec:        `{"clusterID":"id","monitors":["10.0.0.1:6789"],"userID":"admin","userKey":"` + testUserKey + `"}`,
		want:        `{"clusterID":"id","monitors":["10.0.0.1:6789"],"userID":"admin","userKey":"` + testUserKey + `"}`,
		annotations: []string{legacyStatus},
	},
}

func status(extra string) string { return strings.Replace(readyStatus, "%s", extra, 1) }

func TestV1alpha2ServedNextToStoredV1alpha1(t *testing.T) {
	env, err := crdtest.Start(crdtest.Options{CRDPaths: []string{"../../../../crds"}})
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
	old := func(resource string) dynamic.ResourceInterface { return api.Resource(gvr(oldVersion, resource)) }
	current := func(resource string) dynamic.ResourceInterface { return api.Resource(gvr(newVersion, resource)) }

	created := map[string]*unstructured.Unstructured{}
	store := func(lax bool) {
		for _, o := range storedObjects {
			if o.lax != lax {
				continue
			}
			obj := object(t, oldVersion, o.resource, o.name, o.spec)
			obj.SetFinalizers([]string{finalizers[o.resource]})
			obj.SetLabels(map[string]string{"storage.deckhouse.io/managed-by": "test"})
			obj.SetAnnotations(map[string]string{"storage.deckhouse.io/reserved-percent": "1"})
			if _, err := old(o.resource).Create(ctx, obj, metav1.CreateOptions{}); err != nil {
				t.Fatalf("create %s: %v", o.name, err)
			}
			patch(t, old(o.resource), o.name, `{"status":`+o.status+`}`, "status")
			created[o.name] = get(t, old(o.resource), o.name)
		}
	}
	store(false)
	restore := dropClassValidation(t, api)
	store(true)
	restore()

	server := httptest.NewTLSServer(routes())
	t.Cleanup(server.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	for _, resource := range []string{classes, connections} {
		enableConversion(t, api, resource, server.URL+conversion.Path, ca)
	}
	installConversionPolicy(t, kubernetes.NewForConfigOrDie(env.Config))
	waitFor(t, "the admission policy", func() bool {
		_, err := current(classes).Patch(ctx, "rbd-canonical", types.MergePatchType, annotationPatch(legacyRBD, "{}"), metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
		return apierrors.IsForbidden(err)
	})

	t.Run("LIST returns every object in both versions", func(t *testing.T) {
		for _, resource := range []string{classes, connections} {
			want := 0
			for _, o := range storedObjects {
				if o.resource == resource {
					want++
				}
			}
			for _, client := range []dynamic.ResourceInterface{old(resource), current(resource)} {
				list, err := client.List(ctx, metav1.ListOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if len(list.Items) != want {
					t.Fatalf("%s: %d objects, want %d", resource, len(list.Items), want)
				}
			}
		}
	})

	for _, o := range storedObjects {
		t.Run(o.name, func(t *testing.T) {
			before := created[o.name]
			got := get(t, current(o.resource), o.name)
			if got.GetUID() != before.GetUID() {
				t.Fatal("v1alpha2 returned another object")
			}
			if diff := cmp.Diff(jsonMap(t, o.want), got.Object["spec"]); diff != "" {
				t.Fatalf("v1alpha2 spec (-want +got):\n%s", diff)
			}
			requireStatusWithoutDeprecated(t, before, got)
			var legacy []string
			for key, value := range got.GetAnnotations() {
				if strings.HasPrefix(key, annotationPrefix) {
					legacy = append(legacy, key)
				}
				if strings.Contains(value, testUserKey) {
					t.Fatalf("annotation %s holds the user key", key)
				}
			}
			slices.Sort(legacy)
			slices.Sort(o.annotations)
			if !slices.Equal(legacy, o.annotations) {
				t.Fatalf("annotations %v, want %v", legacy, o.annotations)
			}

			patch(t, current(o.resource), o.name, `{"metadata":{"labels":{"patched":"v1alpha2"}}}`)
			requireUnchanged(t, before, get(t, old(o.resource), o.name))

			obj := get(t, current(o.resource), o.name)
			obj.SetLabels(map[string]string{"updated": "v1alpha2"})
			if _, err := current(o.resource).Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
				t.Fatalf("update through v1alpha2: %v", err)
			}
			requireUnchanged(t, before, get(t, old(o.resource), o.name))

			obj = get(t, old(o.resource), o.name)
			obj.SetLabels(map[string]string{"updated": "v1alpha1"})
			if _, err := old(o.resource).Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
				t.Fatalf("update through v1alpha1: %v", err)
			}
			patch(t, old(o.resource), o.name, `{"metadata":{"labels":{"patched":"v1alpha1"}}}`)
			stored := get(t, old(o.resource), o.name)
			requireUnchanged(t, before, stored)
			if want := map[string]string{"updated": "v1alpha1", "patched": "v1alpha1"}; !reflect.DeepEqual(stored.GetLabels(), want) {
				t.Fatalf("labels %v, want %v", stored.GetLabels(), want)
			}
		})
	}

	t.Run("conversion annotations are protected", func(t *testing.T) {
		for _, o := range storedObjects {
			for _, key := range legacyAnnotations {
				for name, body := range map[string][]byte{"set": annotationPatch(key, "forged"), "removed": []byte(`{"metadata":{"annotations":{"` + key + `":null}}}`)} {
					_, err := current(o.resource).Patch(ctx, o.name, types.MergePatchType, body, metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
					noop := name == "removed" && !slices.Contains(o.annotations, key)
					if noop && err != nil || !noop && !apierrors.IsForbidden(err) {
						t.Errorf("%s: %s %s: %v", o.name, key, name, err)
					}
				}
			}
		}
		// The status subresource is a separate way to reach the object.
		patch(t, current(classes), "rbd-canonical", string(annotationPatch(legacyRBD, "{}")), "status")
		if stored := get(t, current(classes), "rbd-canonical"); stored.GetAnnotations()[legacyRBD] != "" {
			t.Error("a status patch set a conversion annotation")
		}
	})

	t.Run("an exported object is restored", func(t *testing.T) {
		for _, o := range storedObjects {
			if o.lax {
				continue
			}
			exported := get(t, current(o.resource), o.name)
			restored := exported.DeepCopy()
			restored.SetName("restored-" + o.name)
			restored.SetResourceVersion("")
			restored.SetUID("")
			if _, err := current(o.resource).Create(ctx, restored, metav1.CreateOptions{}); err != nil {
				t.Errorf("%s: %s", o.name, apierrors.ReasonForError(err))
				continue
			}
			got := get(t, old(o.resource), restored.GetName())
			if diff := cmp.Diff(created[o.name].Object["spec"], got.Object["spec"]); diff != "" && o.resource != connections {
				t.Errorf("%s (-want +got):\n%s", o.name, diff)
			}
			if !reflect.DeepEqual(created[o.name].Object["spec"], got.Object["spec"]) {
				t.Errorf("%s: the restored specification differs", o.name)
			}
			if err := old(o.resource).Delete(ctx, restored.GetName(), metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("values that JSON escapes are restored", func(t *testing.T) {
		for i, suffix := range []string{"<x>", `a"b`, `a\\b`, "a\nb", "a\u2028b", `","pool":"q`} {
			name := "escaped-" + string(rune('a'+i))
			obj := object(t, oldVersion, classes, name, `{"clusterConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"}}`)
			if err := unstructured.SetNestedMap(obj.Object, map[string]any{"defaultFSType": "xfs", "pool": ""}, "spec", "rbd"); err != nil {
				t.Fatal(err)
			}
			if err := unstructured.SetNestedField(obj.Object, "conn"+suffix, "spec", "clusterConnectionName"); err != nil {
				t.Fatal(err)
			}
			original, err := old(classes).Create(ctx, obj, metav1.CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			exported := get(t, current(classes), name)
			if err := old(classes).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			exported.SetResourceVersion("")
			exported.SetUID("")
			if _, err := current(classes).Create(ctx, exported, metav1.CreateOptions{}); err != nil {
				t.Errorf("%q: %v", suffix, err)
				continue
			}
			if diff := cmp.Diff(original.Object["spec"], get(t, old(classes), name).Object["spec"]); diff != "" {
				t.Errorf("%q (-want +got):\n%s", suffix, diff)
			}
			if err := old(classes).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("conversion annotations cannot create what v1alpha1 rejects", func(t *testing.T) {
		cephFS := `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"}}`
		for _, tt := range []struct{ key, value string }{
			{legacyRBD, `{"defaultFSType":"xfs","pool":"forbidden"}`},
			{legacyRBD, `{"pool":"forbidden","defaultFSType":"xfs"}`},
			{legacyRBD, `{ "pool": "forbidden" }`},
			{legacyRBD, `{"\u0070ool":"forbidden"}`},
			{legacyRBD, `{"POOL":"forbidden"}`},
			{legacyRBD, `{"defaultFSType":"x\\","pool":"forbidden"}`},
			{legacyRBD, `{"defaultFSType":"x\\\\","pool":"forbidden"}`},
			{legacyRBD, `{"pool":"","pool":"forbidden"}`},
			{legacyConnection, `{"storageConnectionName":"ceph","clusterConnectionName":"other"}`},
			{legacyConnection, `{"storageConnectionName":"","clusterConnectionName":"ceph"}`},
			{legacyConnection, `{"clusterConnectionName":""}`},
			{legacyClusterAuthenticationName, ""},
		} {
			obj := object(t, newVersion, classes, "forged", cephFS)
			obj.SetAnnotations(map[string]string{tt.key: tt.value})
			if _, err := current(classes).Create(ctx, obj, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}); !apierrors.IsInvalid(err) {
				t.Errorf("%s=%s: %v, want Invalid", tt.key, tt.value, err)
			}
		}
	})

	t.Run("a class older than the validation keeps its immutable fields", func(t *testing.T) {
		for name, body := range map[string]string{
			"rbd-elastic":      `{"spec":{"storageConnectionName":"other"}}`,
			"rbd-canonical":    `{"spec":{"fsType":null}}`,
			"cephfs-elastic":   `{"spec":{"cephFS":{"fsName":"other"}}}`,
			"cephfs-with-pool": `{"spec":{"pool":"other"}}`,
			"both-connections": `{"spec":{"pool":"other"}}`,
		} {
			_, err := current(classes).Patch(ctx, name, types.MergePatchType, []byte(body), metav1.PatchOptions{})
			if !apierrors.IsInvalid(err) {
				t.Errorf("%s: %s: %v, want Invalid", name, body, err)
			}
			requireUnchanged(t, created[name], get(t, old(classes), name))
		}
		patch(t, current(classes), "rbd-empty-fs", `{"spec":{"fsType":"xfs"}}`)
		if fs, _, _ := unstructured.NestedString(get(t, old(classes), "rbd-empty-fs").Object, "spec", "rbd", "defaultFSType"); fs != "xfs" {
			t.Errorf("an empty file system was set to %q", fs)
		}
	})

	t.Run("create in v1alpha2", func(t *testing.T) {
		for _, tt := range []struct{ name, spec, stored, read string }{
			{
				"new-rbd", `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","pool":"p"}`,
				`{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","rbd":{"pool":"p","defaultFSType":"ext4"}}`,
				`{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","pool":"p","fsType":"ext4"}`,
			},
			{
				"new-cephfs", `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"}}`,
				`{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"}}`,
				`{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"}}`,
			},
		} {
			if _, err := current(classes).Create(ctx, object(t, newVersion, classes, tt.name, tt.spec), metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(jsonMap(t, tt.stored), get(t, old(classes), tt.name).Object["spec"]); diff != "" {
				t.Errorf("%s in v1alpha1 (-want +got):\n%s", tt.name, diff)
			}
			got := get(t, current(classes), tt.name)
			if diff := cmp.Diff(jsonMap(t, tt.read), got.Object["spec"]); diff != "" {
				t.Errorf("%s in v1alpha2 (-want +got):\n%s", tt.name, diff)
			}
			obj := object(t, newVersion, classes, tt.name, tt.spec)
			obj.SetResourceVersion(got.GetResourceVersion())
			if _, err := current(classes).Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
				t.Errorf("%s: replace with the same manifest: %v", tt.name, err)
			}
			if diff := cmp.Diff(jsonMap(t, tt.stored), get(t, old(classes), tt.name).Object["spec"]); diff != "" {
				t.Errorf("%s after a replace (-want +got):\n%s", tt.name, diff)
			}
		}
	})

	t.Run("create in v1alpha1 with the webhook", func(t *testing.T) {
		spec := `{"clusterConnectionName":"ec","reclaimPolicy":"Delete","type":"RBD","rbd":{"pool":"p"}}`
		if _, err := old(classes).Create(ctx, object(t, oldVersion, classes, "new-old", spec), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		want := `{"clusterConnectionName":"ec","reclaimPolicy":"Delete","type":"RBD","rbd":{"pool":"p","defaultFSType":"ext4"}}`
		if diff := cmp.Diff(jsonMap(t, want), get(t, old(classes), "new-old").Object["spec"]); diff != "" {
			t.Errorf("v1alpha1 (-want +got):\n%s", diff)
		}
	})

	t.Run("server-side apply of a v1alpha2 manifest over a v1alpha1 class", func(t *testing.T) {
		manifest := object(t, newVersion, classes, "rbd-elastic", `{"storageConnectionName":"ec","reclaimPolicy":"Delete","type":"RBD","fsType":"ext4","pool":"p"}`)
		if _, err := current(classes).Apply(ctx, manifest.GetName(), manifest, metav1.ApplyOptions{FieldManager: "gitops"}); err != nil {
			t.Fatal(err)
		}
		requireUnchanged(t, created["rbd-elastic"], get(t, old(classes), "rbd-elastic"))
	})

	t.Run("connection spec is written through v1alpha2", func(t *testing.T) {
		const rotated = "AQDrotatedROTATEDrotatedROTATEDrotated=="
		patch(t, current(connections), "connection", `{"spec":{"userKey":"`+rotated+`","monitors":["10.0.0.2:6789"]}}`)
		stored := get(t, old(connections), "connection")
		want := jsonMap(t, `{"clusterID":"id","monitors":["10.0.0.2:6789"],"userID":"admin","userKey":"`+rotated+`","cephFS":{"subvolumeGroup":"csi"}}`)
		if !reflect.DeepEqual(stored.Object["spec"], want) {
			t.Fatal("the connection was not stored as written")
		}
		for name, body := range map[string]string{
			"clusterID":      `{"spec":{"clusterID":"other"}}`,
			"subvolumeGroup": `{"spec":{"cephFS":{"subvolumeGroup":"other"}}}`,
			"cephFS":         `{"spec":{"cephFS":null}}`,
			"userKey":        `{"spec":{"userKey":""}}`,
		} {
			if _, err := current(connections).Patch(ctx, "connection", types.MergePatchType, []byte(body), metav1.PatchOptions{}); !apierrors.IsInvalid(err) {
				t.Errorf("%s: %v, want Invalid", name, err)
			}
		}
	})

	t.Run("status is written through v1alpha2", func(t *testing.T) {
		for resource, name := range map[string]string{classes: "cephfs-empty-rbd", connections: "connection-old-status"} {
			patch(t, current(resource), name, `{"status":`+strings.Replace(failed, `"phase":"Failed","reason":"broken",`, "", 1)+`}`, "status")
			got, _, _ := unstructured.NestedMap(get(t, old(resource), name).Object, "status")
			if got["phase"] != "Failed" || got["reason"] != "broken" {
				t.Errorf("%s: phase=%v reason=%v, want them to follow Ready", name, got["phase"], got["reason"])
			}
			if annotation, present := get(t, current(resource), name).GetAnnotations()[legacyStatus]; present {
				t.Errorf("%s: the replaced status is still preserved: %s", name, annotation)
			}
		}
	})

	// The list of file systems came after the field, so a cluster can hold a class
	// with a value the list lacks: the controller still has to write its status.
	t.Run("the status of a class with an unlisted file system is written", func(t *testing.T) {
		for _, client := range []dynamic.ResourceInterface{old(classes), current(classes)} {
			obj := get(t, client, "rbd-unlisted-fs")
			if err := unstructured.SetNestedField(obj.Object, int64(7), "status", "observedGeneration"); err != nil {
				t.Fatal(err)
			}
			if _, err := client.UpdateStatus(ctx, obj, metav1.UpdateOptions{}); err != nil {
				t.Errorf("status through %s: %v", obj.GetAPIVersion(), err)
			}
		}
	})

	t.Run("only v1alpha1 is stored", func(t *testing.T) {
		for _, resource := range []string{classes, connections} {
			crd := get(t, api.Resource(crdGVR), resource+".storage.deckhouse.io")
			versions, _, _ := unstructured.NestedStringSlice(crd.Object, "status", "storedVersions")
			if !slices.Equal(versions, []string{oldVersion}) {
				t.Errorf("%s: storedVersions=%v", resource, versions)
			}
		}
	})

	// The module is off: its webhook is gone, the CRDs still name it. Every
	// object below was last written through v1alpha2 at least once, so its
	// managedFields name that version.
	t.Run("v1alpha1 works without the webhook", func(t *testing.T) {
		server.Close()
		waitFor(t, "v1alpha2 to fail", func() bool {
			_, err := current(classes).Get(ctx, "rbd-elastic", metav1.GetOptions{})
			return err != nil && !apierrors.IsNotFound(err)
		})
		if _, err := old(classes).Create(ctx, object(t, oldVersion, classes, "webhook-down", storedObjects[0].spec), metav1.CreateOptions{}); err != nil {
			t.Errorf("create: %v", err)
		}
		cleanup := modulehooks.DeleteOptions{Namespace: webhookNamespace, Finalizers: []string{finalizers[classes], finalizers[connections]}}
		for _, kind := range []string{kinds[connections], kinds[classes]} {
			cleanup.CustomResources = append(cleanup.CustomResources, modulehooks.CustomResource{Group: "storage.deckhouse.io", Version: oldVersion, Kind: kind})
		}
		if err := modulehooks.RemoveOnDelete(ctx, env.Client, cleanup); err != nil {
			t.Fatalf("remove finalizers: %v", err)
		}
		for _, o := range storedObjects {
			if left := get(t, old(o.resource), o.name).GetFinalizers(); len(left) != 0 {
				t.Errorf("%s: finalizers %v are left", o.name, left)
			}
			if err := old(o.resource).Delete(ctx, o.name, metav1.DeleteOptions{}); err != nil {
				t.Errorf("delete %s: %v", o.name, err)
			}
			if _, err := old(o.resource).Get(ctx, o.name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Errorf("get %s after the deletion: %v", o.name, err)
			}
		}
	})
}

var (
	crdGVR = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	kinds  = map[string]string{classes: "CephStorageClass", connections: "CephClusterConnection"}

	finalizers = map[string]string{
		classes:     "storage.deckhouse.io/ceph-storage-class-controller",
		connections: "storage.deckhouse.io/ceph-cluster-connection-controller",
	}
)

func gvr(version, resource string) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "storage.deckhouse.io", Version: version, Resource: resource}
}

func object(t *testing.T, version, resource, name, spec string) *unstructured.Unstructured {
	t.Helper()
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "storage.deckhouse.io/" + version, "kind": kinds[resource],
		"metadata": map[string]any{"name": name},
		"spec":     jsonMap(t, spec),
	}}
}

func jsonMap(t *testing.T, raw string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func annotationPatch(key, value string) []byte {
	raw, _ := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{key: value}}})
	return raw
}

func get(t *testing.T, client dynamic.ResourceInterface, name string) *unstructured.Unstructured {
	t.Helper()
	obj, err := client.Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return obj
}

func patch(t *testing.T, client dynamic.ResourceInterface, name, body string, subresources ...string) {
	t.Helper()
	if _, err := client.Patch(t.Context(), name, types.MergePatchType, []byte(body), metav1.PatchOptions{}, subresources...); err != nil {
		t.Fatalf("patch %s: %v", name, err)
	}
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	err := wait.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, 30*time.Second, true, func(context.Context) (bool, error) { return done(), nil })
	if err != nil {
		t.Fatalf("waiting for %s: %v", what, err)
	}
}

func requireStatusWithoutDeprecated(t *testing.T, stored, got *unstructured.Unstructured) {
	t.Helper()
	want, _, _ := unstructured.NestedMap(stored.Object, "status")
	delete(want, "phase")
	delete(want, "reason")
	if diff := cmp.Diff(want, got.Object["status"]); diff != "" {
		t.Fatalf("v1alpha2 status (-want +got):\n%s", diff)
	}
}

func requireUnchanged(t *testing.T, before, after *unstructured.Unstructured) {
	t.Helper()
	if after.GetUID() != before.GetUID() || after.GetGeneration() != before.GetGeneration() {
		t.Fatalf("uid %s generation %d, want %s and %d", after.GetUID(), after.GetGeneration(), before.GetUID(), before.GetGeneration())
	}
	for _, field := range []string{"spec", "status"} {
		if !reflect.DeepEqual(before.Object[field], after.Object[field]) {
			t.Fatalf("the stored %s changed", field)
		}
	}
	if !reflect.DeepEqual(before.GetAnnotations(), after.GetAnnotations()) || !reflect.DeepEqual(before.GetFinalizers(), after.GetFinalizers()) {
		t.Fatalf("the stored metadata changed: annotations %v, finalizers %v", after.GetAnnotations(), after.GetFinalizers())
	}
}

// dropClassValidation makes the stored version of CephStorageClass accept what
// earlier releases stored, until the returned function puts the schema back.
func dropClassValidation(t *testing.T, api dynamic.Interface) func() {
	t.Helper()
	crds := api.Resource(crdGVR)
	name := classes + ".storage.deckhouse.io"
	original := get(t, crds, name)
	invalid := object(t, oldVersion, classes, "probe", `{"clusterConnectionName":"","reclaimPolicy":"Delete","type":"RBD"}`)
	accepted := func() bool {
		_, err := api.Resource(gvr(oldVersion, classes)).Create(t.Context(), invalid, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err == nil
	}
	setVersions := func(versions any) {
		crd := get(t, crds, name)
		if err := unstructured.SetNestedField(crd.Object, versions, "spec", "versions"); err != nil {
			t.Fatal(err)
		}
		if _, err := crds.Update(t.Context(), crd, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	versions, _, _ := unstructured.NestedSlice(original.Object, "spec", "versions")
	for _, raw := range versions {
		version := raw.(map[string]any)
		if version["name"] != oldVersion {
			continue
		}
		spec, _, _ := unstructured.NestedFieldNoCopy(version, "schema", "openAPIV3Schema", "properties", "spec")
		node := spec.(map[string]any)
		delete(node, "x-kubernetes-validations")
		for _, field := range []string{"clusterConnectionName", "storageConnectionName"} {
			unstructured.RemoveNestedField(node, "properties", field, "minLength")
		}
		unstructured.RemoveNestedField(node, "properties", "rbd", "properties", "defaultFSType", "enum")
	}
	setVersions(versions)
	waitFor(t, "the schema without validation", accepted)
	return func() {
		restored, _, _ := unstructured.NestedSlice(original.Object, "spec", "versions")
		setVersions(restored)
		waitFor(t, "the schema with validation", func() bool { return !accepted() })
	}
}

func enableConversion(t *testing.T, api dynamic.Interface, resource, url string, ca []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"spec": map[string]any{"conversion": map[string]any{
		"strategy": "Webhook",
		"webhook": map[string]any{
			"conversionReviewVersions": []string{"v1"},
			"clientConfig":             map[string]any{"url": url, "caBundle": ca},
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	patch(t, api.Resource(crdGVR), resource+".storage.deckhouse.io", string(body))
	waitFor(t, "the conversion of "+resource, func() bool {
		list, err := api.Resource(gvr(newVersion, resource)).List(t.Context(), metav1.ListOptions{})
		if err != nil {
			return false
		}
		return slices.ContainsFunc(list.Items, func(obj unstructured.Unstructured) bool {
			return obj.GetAnnotations()[legacyStatus] != ""
		})
	})
}

func installConversionPolicy(t *testing.T, client kubernetes.Interface) {
	t.Helper()
	raw, err := os.ReadFile("../../../../templates/controller/conversion-markers.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var manifest []byte
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if !bytes.Contains(line, []byte("{{")) {
			manifest = append(append(manifest, line...), '\n')
		}
	}
	policyYAML, bindingYAML, ok := bytes.Cut(manifest, []byte("\n---\n"))
	if !ok {
		t.Fatal("conversion admission policy has no binding")
	}
	var policy admissionv1.ValidatingAdmissionPolicy
	if err := yaml.Unmarshal(policyYAML, &policy); err != nil {
		t.Fatal(err)
	}
	for _, key := range legacyAnnotations {
		if !strings.Contains(policy.Spec.Variables[0].Expression, `"`+key+`"`) {
			t.Errorf("the admission policy does not protect %s", key)
		}
	}
	var binding admissionv1.ValidatingAdmissionPolicyBinding
	if err := yaml.Unmarshal(bindingYAML, &binding); err != nil {
		t.Fatal(err)
	}
	admission := client.AdmissionregistrationV1()
	if _, err := admission.ValidatingAdmissionPolicies().Create(t.Context(), &policy, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := admission.ValidatingAdmissionPolicyBindings().Create(t.Context(), &binding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}
