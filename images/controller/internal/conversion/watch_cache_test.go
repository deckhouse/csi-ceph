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
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	extclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/typed/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"

	"github.com/deckhouse/sds-common-lib/conversion"
	"github.com/deckhouse/sds-common-lib/crdtest"
)

var cacheResource = schema.GroupVersionResource{Group: "storage.deckhouse.io", Version: "v1alpha2", Resource: "cephstorageclasses"}

func cacheObject(version, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "storage.deckhouse.io/" + version, "kind": "CephStorageClass",
		"metadata": map[string]any{"name": name},
		"spec":     map[string]any{"storageConnectionName": "array", "reclaimPolicy": "Delete", "type": "CephFS", "cephFS": map[string]any{"fsName": "fs"}},
	}}
}

// Every pass must patch the complete set of one revision or fail.
func TestRewriteListsOneRevision(t *testing.T) {
	const revision = "42"
	expired := apierrors.NewResourceExpired("compacted")
	for _, tt := range []struct {
		name    string
		fail    map[int]error
		patched int
		wantErr string
	}{
		{name: "objects missing from the watch cache", patched: 3},
		{name: "revision expires before the first page", fail: map[int]error{1: expired}, patched: 3},
		{name: "revision expires between pages", fail: map[int]error{2: expired}, patched: 3},
		{name: "revision keeps expiring", fail: map[int]error{1: expired, 3: expired, 5: expired, 7: expired, 9: expired}, wantErr: "Expired"},
		{name: "conversion fails on the second page", fail: map[int]error{2: errors.New("conversion webhook failed")}, wantErr: "list"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lists := 0
			var patched []string
			client := classClient{
				list: func(opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					err := tt.fail[lists]
					lists++
					if err != nil {
						return nil, err
					}
					list := &unstructured.UnstructuredList{}
					list.SetResourceVersion(revision)
					switch {
					case opts.Continue == "next":
						if opts.ResourceVersion != "" || opts.ResourceVersionMatch != "" {
							t.Error("the API rejects a revision together with a continue token")
						}
						list.Items = []unstructured.Unstructured{*cacheObject("v1alpha2", "c")}
					case opts.ResourceVersionMatch == metav1.ResourceVersionMatchExact && opts.ResourceVersion == revision:
						list.Items = []unstructured.Unstructured{*cacheObject("v1alpha2", "a"), *cacheObject("v1alpha2", "b")}
						list.SetContinue("next")
					}
					return list, nil
				},
				patch: func(name string) { patched = append(patched, name) },
			}
			crd := &extv1.CustomResourceDefinition{Spec: extv1.CustomResourceDefinitionSpec{
				Group: cacheResource.Group, Names: extv1.CustomResourceDefinitionNames{Plural: cacheResource.Resource},
			}}
			err := (&migrator{objects: client}).rewrite(t.Context(), crd)
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("got %v, want an error with %q", err, tt.wantErr)
			}
			if want := []string{"a", "b", "c"}[:tt.patched]; !slices.Equal(patched, want) {
				t.Fatalf("patched %v, want %v", patched, want)
			}
		})
	}
}

// classClient passes on the list options, which the fake dynamic client drops.
type classClient struct {
	dynamic.NamespaceableResourceInterface
	list  func(metav1.ListOptions) (*unstructured.UnstructuredList, error)
	patch func(name string)
}

func (c classClient) Resource(schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return c
}

func (c classClient) List(_ context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	return c.list(opts)
}

func (c classClient) Patch(_ context.Context, name string, _ types.PatchType, _ []byte, _ metav1.PatchOptions, _ ...string) (*unstructured.Unstructured, error) {
	c.patch(name)
	return cacheObject("v1alpha2", name), nil
}

// serviceCRDs shows the webhook of the test server as the Service that the
// migrator waits for. kube-apiserver cannot reach a Service in envtest.
type serviceCRDs struct {
	extclient.CustomResourceDefinitionInterface
}

func (c serviceCRDs) Get(ctx context.Context, name string, opts metav1.GetOptions) (*extv1.CustomResourceDefinition, error) {
	crd, err := c.CustomResourceDefinitionInterface.Get(ctx, name, opts)
	if err == nil {
		config := crd.Spec.Conversion.Webhook.ClientConfig
		config.URL = nil
		config.Service = &extv1.ServiceReference{Namespace: webhookNamespace, Name: webhookName, Path: new(conversion.Path), Port: new(int32(443))}
	}
	return crd, err
}

// An API server that has not seen the new storage version yet can store a
// v1alpha1 object while the webhook is down. The watch cache of Kubernetes
// 1.31.0 then loses the object for good, which must not complete the rewrite.
func TestCheckpointCoversObjectsMissingFromWatchCache(t *testing.T) {
	if os.Getenv(crdtest.AssetsEnv) != "" {
		t.Skip("only some API servers lose the object, and " + crdtest.AssetsEnv + " fixes the version")
	}
	t.Setenv(crdtest.KubernetesVersionEnv, "1.31.0")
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
	var offline atomic.Bool
	var conversions atomic.Uint64
	handler := routes()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			http.Error(w, "conversion unavailable", http.StatusServiceUnavailable)
			return
		}
		conversions.Add(1)
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	crds := extclient.NewForConfigOrDie(env.Config).CustomResourceDefinitions()
	crd, err := crds.Get(ctx, cacheResource.GroupResource().String(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	crd.Spec.Conversion = &extv1.CustomResourceConversion{Strategy: extv1.WebhookConverter, Webhook: &extv1.WebhookConversion{
		ClientConfig: &extv1.WebhookClientConfig{URL: new(server.URL + conversion.Path), CABundle: ca}, ConversionReviewVersions: []string{"v1"},
	}}
	if crd, err = crds.Update(ctx, crd, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	crd.Status.StoredVersions = []string{"v1alpha1", "v1alpha2"}
	if _, err := crds.UpdateStatus(ctx, crd, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	objects := dynamic.NewForConfigOrDie(env.Config)
	classes := objects.Resource(cacheResource)
	if _, err := classes.Create(ctx, cacheObject("v1alpha2", "visible"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Reading v1alpha1 needs conversion once the API server uses the new CRD.
	legacy := cacheResource
	legacy.Version = "v1alpha1"
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
		before := conversions.Load()
		if _, err := objects.Resource(legacy).Get(ctx, "visible", metav1.GetOptions{}); err != nil || conversions.Load() == before {
			return false, nil
		}
		list, err := classes.List(ctx, metav1.ListOptions{Limit: 1})
		return err == nil && len(list.Items) == 1, nil
	}); err != nil {
		t.Fatalf("waiting for the conversion webhook: %v", err)
	}

	etcd := newEtcdGateway(env)
	hidden := cacheObject("v1alpha1", "hidden")
	hidden.SetUID("11111111-1111-1111-1111-111111111111")
	hidden.SetGeneration(1)
	hidden.SetCreationTimestamp(metav1.Now())
	offline.Store(true)
	etcd.put(t, hidden)
	// The cache goes on with the next event that it can convert.
	update := 0
	if err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 25*time.Second, true, func(ctx context.Context) (bool, error) {
		update++
		label := fmt.Appendf(nil, `{"metadata":{"labels":{"update":"%d"}}}`, update)
		if _, err := classes.Patch(ctx, "visible", types.MergePatchType, label, metav1.PatchOptions{}); err != nil {
			return false, err
		}
		list, err := classes.List(ctx, metav1.ListOptions{Limit: 100})
		return err == nil && len(list.Items) == 1, nil
	}); err != nil {
		t.Fatalf("the watch cache did not miss the object: %v", err)
	}

	m := migrator{crds: serviceCRDs{crds}, objects: objects, firstPass: make(map[string]string)}
	if err := m.reconcileCRD(ctx, crd.Name, ca); err == nil {
		t.Fatal("a pass succeeded without the webhook that a stored object needs")
	}
	offline.Store(false)
	for range 2 {
		if err := m.reconcileCRD(ctx, crd.Name, ca); err != nil {
			t.Fatal(err)
		}
	}
	if crd, err = crds.Get(ctx, crd.Name, metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	if crd.Annotations[rewriteAnnotation] != rewriteID(crd) {
		t.Fatal("two complete passes did not record the checkpoint")
	}
	if got := etcd.storedVersion(t, "hidden"); got != "storage.deckhouse.io/v1alpha2" {
		t.Fatalf("the checkpoint is recorded, but an object is still stored as %s", got)
	}
}

// etcdGateway bypasses kube-apiserver through the JSON gateway of etcd.
type etcdGateway struct{ url string }

// newEtcdGateway reads the address that crdtest keeps to itself.
func newEtcdGateway(env *crdtest.Env) etcdGateway {
	plane := reflect.ValueOf(env).Elem().FieldByName("testEnv").Elem().FieldByName("ControlPlane")
	return etcdGateway{url: "http://" + plane.FieldByName("Etcd").Elem().FieldByName("URL").Elem().FieldByName("Host").String()}
}

func (e etcdGateway) call(t *testing.T, method, name string, value []byte, out any) {
	t.Helper()
	key := "/registry/" + cacheResource.Group + "/" + cacheResource.Resource + "/" + name
	body, err := json.Marshal(map[string][]byte{"key": []byte(key), "value": value})
	if value == nil {
		body, err = json.Marshal(map[string]string{"key": base64.StdEncoding.EncodeToString([]byte(key))})
	}
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.url+"/v3/kv/"+method, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("etcd %s: %s", method, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatal(err)
	}
}

func (e etcdGateway) put(t *testing.T, obj *unstructured.Unstructured) {
	t.Helper()
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	e.call(t, "put", obj.GetName(), raw, &struct{}{})
}

func (e etcdGateway) storedVersion(t *testing.T, name string) string {
	t.Helper()
	var found struct{ Kvs []struct{ Value []byte } }
	e.call(t, "range", name, nil, &found)
	if len(found.Kvs) != 1 {
		t.Fatalf("%d stored objects named %s", len(found.Kvs), name)
	}
	var obj metav1.TypeMeta
	if err := json.Unmarshal(found.Kvs[0].Value, &obj); err != nil {
		t.Fatal(err)
	}
	return obj.APIVersion
}
