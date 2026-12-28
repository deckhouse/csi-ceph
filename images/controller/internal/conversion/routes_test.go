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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

const testUserKey = "AQDtestTESTtestTESTtestTESTtestTESTtest=="

func TestStorageClassSpec(t *testing.T) {
	for _, tt := range []struct {
		name string
		old  string
		// stored is the v1alpha1 spec after the round trip, old when empty.
		stored      string
		current     string
		annotations map[string]string
	}{
		{
			name:    "RBD, canonical connection",
			old:     `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","rbd":{"pool":"p","defaultFSType":"xfs"}}`,
			current: `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","pool":"p","fsType":"xfs"}`,
		},
		{
			name:        "RBD, sds-elastic",
			old:         `{"type":"RBD","reclaimPolicy":"Delete","clusterConnectionName":"ec","rbd":{"pool":"p","defaultFSType":"ext4"}}`,
			current:     `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ec","pool":"p","fsType":"ext4"}`,
			annotations: map[string]string{legacyConnection: `{"clusterConnectionName":"ec"}`},
		},
		{
			name:    "RBD dataPool, canonical connection",
			old:     `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","rbd":{"pool":"p","dataPool":"ec-data","defaultFSType":"xfs"}}`,
			current: `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","pool":"p","dataPool":"ec-data","fsType":"xfs"}`,
		},
		{
			name:        "RBD dataPool, legacy connection",
			old:         `{"type":"RBD","reclaimPolicy":"Delete","clusterConnectionName":"ec","rbd":{"pool":"p","dataPool":"ec-data","defaultFSType":"ext4"}}`,
			current:     `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ec","pool":"p","dataPool":"ec-data","fsType":"ext4"}`,
			annotations: map[string]string{legacyConnection: `{"clusterConnectionName":"ec"}`},
		},
		{
			name:    "RBD dataPool without the defaulted file system",
			old:     `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","rbd":{"pool":"p","dataPool":"ec-data"}}`,
			stored:  `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","rbd":{"pool":"p","dataPool":"ec-data","defaultFSType":"ext4"}}`,
			current: `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","pool":"p","dataPool":"ec-data","fsType":"ext4"}`,
		},
		{
			name:    "CephFS with a dataPool",
			old:     `{"type":"CephFS","reclaimPolicy":"Delete","storageConnectionName":"ceph","cephFS":{"fsName":"fs","dataPool":"fs-data"}}`,
			current: `{"type":"CephFS","reclaimPolicy":"Delete","storageConnectionName":"ceph","cephFS":{"fsName":"fs","dataPool":"fs-data"}}`,
		},
		{
			name:        "CephFS with an RBD dataPool under relaxed validation",
			old:         `{"type":"CephFS","reclaimPolicy":"Delete","storageConnectionName":"ceph","cephFS":{"fsName":"fs"},"rbd":{"defaultFSType":"xfs","dataPool":"ec-data"}}`,
			current:     `{"type":"CephFS","reclaimPolicy":"Delete","storageConnectionName":"ceph","cephFS":{"fsName":"fs"}}`,
			annotations: map[string]string{legacyRBD: `{"defaultFSType":"xfs","dataPool":"ec-data"}`},
		},
		{
			name:        "CephFS, sds-elastic",
			old:         `{"type":"CephFS","reclaimPolicy":"Delete","clusterConnectionName":"ec","cephFS":{"fsName":"fs"}}`,
			current:     `{"type":"CephFS","reclaimPolicy":"Delete","storageConnectionName":"ec","cephFS":{"fsName":"fs"}}`,
			annotations: map[string]string{legacyConnection: `{"clusterConnectionName":"ec"}`},
		},
		{
			name:        "ignored clusterAuthenticationName",
			old:         `{"type":"CephFS","reclaimPolicy":"Retain","storageConnectionName":"ceph","clusterAuthenticationName":"auth","cephFS":{"fsName":"fs"}}`,
			current:     `{"type":"CephFS","reclaimPolicy":"Retain","storageConnectionName":"ceph","cephFS":{"fsName":"fs"}}`,
			annotations: map[string]string{legacyClusterAuthenticationName: "auth"},
		},
		{
			name:    "RBD without the defaulted file system",
			old:     `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","rbd":{"pool":"p"}}`,
			stored:  `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","rbd":{"pool":"p","defaultFSType":"ext4"}}`,
			current: `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","pool":"p","fsType":"ext4"}`,
		},
		{
			name:    "RBD with an empty file system",
			old:     `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","rbd":{"pool":"p","defaultFSType":""}}`,
			current: `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","pool":"p","fsType":""}`,
		},
		{
			name:    "RBD with an empty cephFS",
			old:     `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","rbd":{"pool":"p","defaultFSType":"ext4"},"cephFS":{}}`,
			current: `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","pool":"p","fsType":"ext4","cephFS":{}}`,
		},
		{
			name:    "RBD with an empty fsName",
			old:     `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","rbd":{"pool":"p","defaultFSType":"ext4"},"cephFS":{"fsName":""}}`,
			current: `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","pool":"p","fsType":"ext4","cephFS":{"fsName":""}}`,
		},
		{
			name:        "CephFS with an empty rbd, as the schema defaults it",
			old:         `{"type":"CephFS","reclaimPolicy":"Delete","storageConnectionName":"ceph","cephFS":{"fsName":"fs"},"rbd":{"defaultFSType":"ext4"}}`,
			current:     `{"type":"CephFS","reclaimPolicy":"Delete","storageConnectionName":"ceph","cephFS":{"fsName":"fs"}}`,
			annotations: map[string]string{legacyRBD: `{"defaultFSType":"ext4"}`},
		},
		{
			name:        "CephFS with empty strings in rbd",
			old:         `{"type":"CephFS","reclaimPolicy":"Delete","storageConnectionName":"ceph","cephFS":{"fsName":"fs"},"rbd":{"defaultFSType":"","pool":""}}`,
			current:     `{"type":"CephFS","reclaimPolicy":"Delete","storageConnectionName":"ceph","cephFS":{"fsName":"fs"}}`,
			annotations: map[string]string{legacyRBD: `{"defaultFSType":"","pool":""}`},
		},
		{
			name:        "CephFS with an RBD pool, older than the validation",
			old:         `{"type":"CephFS","reclaimPolicy":"Delete","storageConnectionName":"ceph","cephFS":{"fsName":"fs"},"rbd":{"defaultFSType":"xfs","pool":"p"}}`,
			current:     `{"type":"CephFS","reclaimPolicy":"Delete","storageConnectionName":"ceph","cephFS":{"fsName":"fs"}}`,
			annotations: map[string]string{legacyRBD: `{"defaultFSType":"xfs","pool":"p"}`},
		},
		{
			name:    "RBD without rbd, older than the validation",
			old:     `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph"}`,
			current: `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph"}`,
		},
		{
			name:        "both connection fields",
			old:         `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"new","clusterConnectionName":"old","rbd":{"pool":"p","defaultFSType":"ext4"}}`,
			current:     `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"new","pool":"p","fsType":"ext4"}`,
			annotations: map[string]string{legacyConnection: `{"storageConnectionName":"new","clusterConnectionName":"old"}`},
		},
		{
			name:        "empty storageConnectionName next to clusterConnectionName",
			old:         `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"","clusterConnectionName":"old","rbd":{"pool":"p","defaultFSType":"ext4"}}`,
			current:     `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"old","pool":"p","fsType":"ext4"}`,
			annotations: map[string]string{legacyConnection: `{"storageConnectionName":"","clusterConnectionName":"old"}`},
		},
		{
			name:        "empty clusterConnectionName",
			old:         `{"type":"RBD","reclaimPolicy":"Delete","clusterConnectionName":"","rbd":{"pool":"p","defaultFSType":"ext4"}}`,
			current:     `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"","pool":"p","fsType":"ext4"}`,
			annotations: map[string]string{legacyConnection: `{"clusterConnectionName":""}`},
		},
		{
			name:    "no connection",
			old:     `{"type":"RBD","reclaimPolicy":"Delete","rbd":{"pool":"p","defaultFSType":"ext4"}}`,
			current: `{"type":"RBD","reclaimPolicy":"Delete","pool":"p","fsType":"ext4"}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			object := func(version, spec string) string {
				return `{"apiVersion":"storage.deckhouse.io/` + version + `","kind":"CephStorageClass","metadata":{"name":"class","uid":"u","annotations":{"foreign":"kept"}},"spec":` + spec + `}`
			}
			up := convert(t, object("v1alpha1", tt.old), "v1alpha2")
			want := parse(t, object("v1alpha2", tt.current))
			annotations := want.GetAnnotations()
			for key, value := range tt.annotations {
				annotations[key] = value
			}
			want.SetAnnotations(annotations)
			requireSame(t, "v1alpha2", want, up)

			stored := tt.stored
			if stored == "" {
				stored = tt.old
			}
			requireSame(t, "v1alpha1 after a round trip", parse(t, object("v1alpha1", stored)), convert(t, encode(t, up), "v1alpha1"))
		})
	}
}

func TestStorageClassCreatedInV1alpha2(t *testing.T) {
	for _, tt := range []struct{ name, current, stored string }{
		{"RBD", `"type":"RBD","pool":"p"`, `"type":"RBD","rbd":{"pool":"p","defaultFSType":"ext4"}`},
		{"RBD dataPool with fsType", `"type":"RBD","pool":"p","dataPool":"data","fsType":"xfs"`, `"type":"RBD","rbd":{"pool":"p","dataPool":"data","defaultFSType":"xfs"}`},
		{"RBD dataPool without fsType", `"type":"RBD","pool":"p","dataPool":"data"`, `"type":"RBD","rbd":{"pool":"p","dataPool":"data","defaultFSType":"ext4"}`},
		// Exercise the conversion route alone, before schema validation.
		{"RBD dataPool only", `"type":"RBD","dataPool":"data"`, `"type":"RBD","rbd":{"dataPool":"data","defaultFSType":"ext4"}`},
		{"CephFS dataPool", `"type":"CephFS","cephFS":{"fsName":"fs","dataPool":"data"}`, `"type":"CephFS","cephFS":{"fsName":"fs","dataPool":"data"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const prefix = `{"reclaimPolicy":"Delete","storageConnectionName":"ceph",`
			current := object(t, newVersion, classes, "class", prefix+tt.current+"}")
			want := object(t, oldVersion, classes, "class", prefix+tt.stored+"}")
			requireSame(t, "v1alpha1", want, convert(t, encode(t, current), oldVersion))
		})
	}
}

// The admission policy keeps such annotations out. Without it they must neither
// fail the conversion nor change what the canonical fields say.
func TestForeignLegacyAnnotationsDoNotWin(t *testing.T) {
	for name, annotations := range map[string]string{
		"unreadable":         `{"` + legacyConnection + `":"{","` + legacyRBD + `":"[]","` + legacyStatus + `":"1"}`,
		"another connection": `{"` + legacyConnection + `":"{\"clusterConnectionName\":\"other\"}"}`,
		"rbd of another type": `{"` + legacyRBD +
			`":"{\"pool\":\"other\",\"defaultFSType\":\"xfs\"}"}`,
	} {
		t.Run(name, func(t *testing.T) {
			down := convert(t, `{"apiVersion":"storage.deckhouse.io/v1alpha2","kind":"CephStorageClass","metadata":{"name":"class","annotations":`+annotations+`},"spec":{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","pool":"p","fsType":"ext4"},"status":{}}`, "v1alpha1")
			requireSame(t, "v1alpha1", parse(t, `{"apiVersion":"storage.deckhouse.io/v1alpha1","kind":"CephStorageClass","metadata":{"name":"class"},"spec":{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","rbd":{"pool":"p","defaultFSType":"ext4"}},"status":{}}`), down)
		})
	}

	for _, pool := range []string{"", "data"} {
		t.Run("forged dataPool over "+pool, func(t *testing.T) {
			current := object(t, newVersion, classes, "class", `{"type":"RBD","reclaimPolicy":"Delete","storageConnectionName":"ceph","pool":"p"}`)
			current.SetAnnotations(map[string]string{legacyRBD: `{"dataPool":"forged"}`})
			if pool != "" {
				if err := unstructured.SetNestedField(current.Object, pool, "spec", "dataPool"); err != nil {
					t.Fatal(err)
				}
			}
			down := convert(t, encode(t, current), oldVersion)
			got, found, err := unstructured.NestedString(down.Object, "spec", "rbd", "dataPool")
			if err != nil || found != (pool != "") || got != pool {
				t.Fatalf("rbd.dataPool = %q, present = %t, error = %v, want %q", got, found, err, pool)
			}
		})
	}

	up := convert(t, `{"apiVersion":"storage.deckhouse.io/v1alpha1","kind":"CephStorageClass","metadata":{"name":"class","annotations":{"`+legacyRBD+`":"{}"}},"spec":{"type":"CephFS","reclaimPolicy":"Delete","storageConnectionName":"ceph","cephFS":{"fsName":"fs"}}}`, "v1alpha2")
	if len(up.GetAnnotations()) != 0 {
		t.Fatalf("a v1alpha1 annotation reached v1alpha2: %v", up.GetAnnotations())
	}
}

func TestStatus(t *testing.T) {
	const capacity = `"capacity":{"pool":"p","size":"100Gi","used":"10Gi","freeOnDisk":"90Gi","updatedAt":"2026-12-01T00:00:00Z","imagesInTrash":2}`
	ready := func(status, message string) string {
		return `"observedGeneration":3,"conditions":[` +
			`{"type":"BackendReady","status":"True","reason":"Reason","message":"probe","lastTransitionTime":"2026-12-01T00:00:00Z"},` +
			`{"type":"Ready","status":"` + status + `","reason":"Reason","message":"` + message + `","lastTransitionTime":"2026-12-01T00:00:00Z","observedGeneration":3}]`
	}
	for _, tt := range []struct {
		name      string
		status    string
		preserved bool
	}{
		{name: "empty", status: `{}`},
		{name: "True", status: `{"phase":"Created","reason":"done",` + ready("True", "done") + `,` + capacity + `}`},
		{name: "False", status: `{"phase":"Failed","reason":"broken",` + ready("False", "broken") + `}`},
		{name: "Unknown", status: `{"reason":"wait",` + ready("Unknown", "wait") + `}`},
		{name: "no message", status: `{"phase":"Created",` + ready("True", "") + `}`},
		{name: "older than conditions", status: `{"phase":"Created","reason":"old text"}`, preserved: true},
		{name: "phase differs", status: `{"phase":"Failed","reason":"done",` + ready("True", "done") + `}`, preserved: true},
		{name: "reason differs", status: `{"phase":"Created","reason":"other",` + ready("True", "done") + `,` + capacity + `}`, preserved: true},
		{name: "phase while Unknown", status: `{"phase":"Created","reason":"wait",` + ready("Unknown", "wait") + `}`, preserved: true},
		{name: "not derived yet", status: `{` + ready("True", "done") + `}`, preserved: true},
		{name: "explicit empty reason", status: `{"phase":"Created","reason":"",` + ready("True", "") + `}`, preserved: true},
	} {
		for _, object := range []string{
			`{"apiVersion":"storage.deckhouse.io/v1alpha1","kind":"CephStorageClass","metadata":{"name":"o"},"spec":{"type":"CephFS","reclaimPolicy":"Delete","storageConnectionName":"ceph","cephFS":{"fsName":"fs"}},"status":` + tt.status + `}`,
			connectionObject(tt.status),
		} {
			t.Run(tt.name+"/"+parse(t, object).GetKind(), func(t *testing.T) {
				up := convert(t, object, "v1alpha2")
				status, _, _ := unstructured.NestedMap(up.Object, "status")
				for _, field := range []string{"phase", "reason"} {
					if _, present := status[field]; present {
						t.Errorf("status.%s is in v1alpha2", field)
					}
				}
				want, _, _ := unstructured.NestedMap(parse(t, object).Object, "status")
				delete(want, "phase")
				delete(want, "reason")
				if diff := cmp.Diff(want, status); diff != "" {
					t.Errorf("the rest of the status changed (-want +got):\n%s", diff)
				}
				if _, present := up.GetAnnotations()[legacyStatus]; present != tt.preserved {
					t.Errorf("annotations %v, want the status preserved: %v", up.GetAnnotations(), tt.preserved)
				}
				requireSame(t, "v1alpha1 after a round trip", parse(t, object), convert(t, encode(t, up), "v1alpha1"))
			})
		}
	}
}

func TestStatusWrittenInV1alpha2ReplacesPreserved(t *testing.T) {
	up := convert(t, connectionObject(`{"phase":"Created","reason":"old text"}`), "v1alpha2")
	if up.GetAnnotations()[legacyStatus] == "" {
		t.Fatal("the old status is not preserved")
	}
	if err := unstructured.SetNestedSlice(up.Object, []any{map[string]any{"type": "Ready", "status": "False", "message": "broken"}}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	down := convert(t, encode(t, up), "v1alpha1")
	phase, _, _ := unstructured.NestedString(down.Object, "status", "phase")
	reason, _, _ := unstructured.NestedString(down.Object, "status", "reason")
	if phase != "Failed" || reason != "broken" || len(down.GetAnnotations()) != 0 {
		t.Fatalf("phase=%q reason=%q annotations=%v", phase, reason, down.GetAnnotations())
	}
}

func TestUserKeyStaysOutOfAnnotations(t *testing.T) {
	for name, tt := range map[string]struct{ key, reason string }{
		"key in the reason":            {testUserKey, "auth with " + testUserKey + " failed"},
		"key JSON escapes":             {`<secret&"key">`, `auth with <secret&"key"> failed`},
		"short key":                    {"k", "ok"},
		"key equal to the annotation":  {"legacy-status", "failed"},
		"key found in the JSON syntax": {`"reason":`, "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			obj := parse(t, connectionObject(`{"phase":"Failed","reason":"x"}`))
			if err := unstructured.SetNestedField(obj.Object, tt.key, "spec", "userKey"); err != nil {
				t.Fatal(err)
			}
			if err := unstructured.SetNestedField(obj.Object, tt.reason, "status", "reason"); err != nil {
				t.Fatal(err)
			}
			up := convert(t, encode(t, obj), "v1alpha2")
			if len(up.GetAnnotations()) != 0 {
				t.Fatal("a status with the user key is in the annotations")
			}
			if key, _, _ := unstructured.NestedString(up.Object, "spec", "userKey"); key != tt.key {
				t.Fatal("the user key changed")
			}
			if key, _, _ := unstructured.NestedString(convert(t, encode(t, up), "v1alpha1").Object, "spec", "userKey"); key != tt.key {
				t.Fatal("the user key changed in the round trip")
			}
		})
	}
}

func TestErrorsDoNotCarryTheUserKey(t *testing.T) {
	body := review(t, "v1alpha3", connectionObject(`{}`))
	if !strings.Contains(body, metav1.StatusFailure) {
		t.Fatalf("an unknown version was converted")
	}
	if strings.Contains(body, testUserKey) {
		t.Fatal("the error carries the user key")
	}
}

func connectionObject(status string) string {
	return `{"apiVersion":"storage.deckhouse.io/v1alpha1","kind":"CephClusterConnection","metadata":{"name":"o"},"spec":{"clusterID":"id","monitors":["10.0.0.1:6789"],"userID":"admin","userKey":"` + testUserKey + `","cephFS":{"subvolumeGroup":"csi"}},"status":` + status + `}`
}

func requireSame(t *testing.T, what string, want, got *unstructured.Unstructured) {
	t.Helper()
	if diff := cmp.Diff(want.Object, got.Object); diff != "" {
		t.Fatalf("%s (-want +got):\n%s", what, diff)
	}
}

func parse(t *testing.T, raw string) *unstructured.Unstructured {
	t.Helper()
	var obj unstructured.Unstructured
	if err := obj.UnmarshalJSON([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	return &obj
}

func encode(t *testing.T, obj *unstructured.Unstructured) string {
	t.Helper()
	raw, err := obj.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func review(t *testing.T, version, raw string) string {
	t.Helper()
	request, err := json.Marshal(extv1.ConversionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "ConversionReview"},
		Request: &extv1.ConversionRequest{
			UID: "test", DesiredAPIVersion: "storage.deckhouse.io/" + version,
			Objects: []runtime.RawExtension{{Raw: []byte(raw)}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	routes().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/convert", bytes.NewReader(request)))
	return w.Body.String()
}

func convert(t *testing.T, raw, version string) *unstructured.Unstructured {
	t.Helper()
	body := review(t, version, raw)
	var response extv1.ConversionReview
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		t.Fatal(err)
	}
	if response.Response == nil || response.Response.Result.Status != metav1.StatusSuccess {
		t.Fatalf("conversion failed: %s", body)
	}
	return parse(t, string(response.Response.ConvertedObjects[0].Raw))
}
