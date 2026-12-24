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

package funcs

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	snapv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/sds-common-lib/conversion"
	"github.com/deckhouse/sds-common-lib/crdtest"
)

const (
	testMigratedLabel = "storage.deckhouse.io/migratedFromCephCSI"
	testUserKey       = "AQDtestTESTtestTESTtestTESTtestTESTtest=="
)

// The hooks run before Helm brings the controller, and with it the conversion
// webhook, back: they must read the connections in every state a disabled
// module can leave them in, and must notice when they cannot.
func TestConnectionsWithoutConversion(t *testing.T) {
	env, err := crdtest.Start(crdtest.Options{
		CRDPaths: []string{"../../../crds"}, AddToScheme: []func(*runtime.Scheme) error{extv1.AddToScheme},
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
	cl := env.Client

	keep := func(map[string]any) error { return nil }
	kind := schema.GroupKind{Group: "storage.deckhouse.io", Kind: CephClusterConnectionKind}
	handler := conversion.Handler{
		{Kind: kind, From: "v1alpha1", To: "v1alpha2"}: keep,
		{Kind: kind, From: "v1alpha2", To: "v1alpha1"}: keep,
	}
	var offline atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() || r.URL.Path != conversion.Path {
			http.Error(w, "conversion unavailable", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	// Changing the CRD also makes kube-apiserver drop its watch cache, as a
	// restart does: the cache may keep objects converted earlier.
	setStorage := func(version, path string) {
		t.Helper()
		crd := &extv1.CustomResourceDefinition{}
		if err := cl.Get(ctx, client.ObjectKey{Name: "cephclusterconnections.storage.deckhouse.io"}, crd); err != nil {
			t.Fatal(err)
		}
		for i := range crd.Spec.Versions {
			crd.Spec.Versions[i].Storage = crd.Spec.Versions[i].Name == version
		}
		url := server.URL + path
		crd.Spec.Conversion = &extv1.CustomResourceConversion{Strategy: extv1.WebhookConverter, Webhook: &extv1.WebhookConversion{
			ClientConfig: &extv1.WebhookClientConfig{URL: &url, CABundle: ca}, ConversionReviewVersions: []string{"v1"},
		}}
		if err := cl.Update(ctx, crd); err != nil {
			t.Fatal(err)
		}
	}
	eventually := func(what string, condition func(context.Context) error) {
		t.Helper()
		var last error
		err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 90*time.Second, true, func(ctx context.Context) (bool, error) {
			last = condition(ctx)
			return last == nil, nil
		})
		if err != nil {
			t.Fatalf("waiting for %s: %v", what, last)
		}
	}
	// storedIn checks that etcd holds the object in this version: only then it
	// can be read without the webhook.
	storedIn := func(ctx context.Context, version, name string) error {
		offline.Store(true)
		defer offline.Store(false)
		return cl.Get(ctx, client.ObjectKey{Name: name}, connection(version, name))
	}
	store := func(version, name string) {
		t.Helper()
		eventually(name+" stored in "+version, func(ctx context.Context) error {
			obj := connection(version, name)
			if err := cl.Create(ctx, obj); err != nil {
				return err
			}
			if err := storedIn(ctx, version, name); err != nil {
				return errors.Join(err, cl.Delete(ctx, obj))
			}
			return nil
		})
	}
	waitConnections := func(want ...ClusterConnection) {
		t.Helper()
		eventually("the connections without conversion", func(ctx context.Context) error {
			got, err := ListClusterConnections(ctx, cl)
			if want == nil {
				if !errors.Is(err, ErrConversionUnavailable) {
					return fmt.Errorf("connections %v, error %v, want %v", got, err, ErrConversionUnavailable)
				}
				return nil
			}
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(got, want) {
				return fmt.Errorf("connections %v, want %v", got, want)
			}
			return nil
		})
		for _, tt := range []struct {
			name string
			want bool
		}{{"former", true}, {"new", len(want) != 1}, {"missing", false}} {
			_, err := GetCephResource(ctx, cl, CephClusterConnectionKind, tt.name)
			if tt.want && err != nil || !tt.want && !apierrors.IsNotFound(err) {
				t.Fatalf("get %s: %v, want it to exist: %v", tt.name, err, tt.want)
			}
		}
	}

	// Disabled on the transition release, enabled on this one.
	setStorage("v1alpha1", conversion.Path)
	store("v1alpha1", "former")
	setStorage("v1alpha2", "/offline")
	waitConnections(ClusterConnection{Name: "former", ClusterID: "id-former"})

	// The controller never got to rewrite the connections.
	setStorage("v1alpha2", conversion.Path)
	store("v1alpha2", "new")
	setStorage("v1alpha2", "/offline")
	waitConnections()

	// Disabled after the rewrite.
	setStorage("v1alpha2", conversion.Path)
	eventually("the rewrite", func(ctx context.Context) error {
		if err := cl.Patch(ctx, connection("v1alpha2", "former"), client.RawPatch(types.MergePatchType, []byte(`{}`))); err != nil {
			return err
		}
		return storedIn(ctx, "v1alpha2", "former")
	})
	setStorage("v1alpha2", "/offline")
	waitConnections(ClusterConnection{Name: "former", ClusterID: "id-former"}, ClusterConnection{Name: "new", ClusterID: "id-new"})
	if err := cl.Get(ctx, client.ObjectKey{Name: "former"}, connection("v1alpha1", "former")); err == nil {
		t.Fatal("v1alpha1 is readable without conversion, the test proves nothing")
	}
}

func connection(version, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "storage.deckhouse.io/" + version, "kind": CephClusterConnectionKind,
		"metadata": map[string]any{"name": name},
		"spec": map[string]any{
			"clusterID": "id-" + name, "monitors": []any{"10.0.0.1:6789"}, "userID": "admin", "userKey": testUserKey,
		},
	}}
}

// kube-apiserver reports a failed conversion of a list in several ways.
func TestReadFallsBackToTheOtherVersion(t *testing.T) {
	connections := schema.GroupResource{Group: "storage.deckhouse.io", Resource: "cephclusterconnections"}
	conversionFailed := apierrors.NewInternalError(errors.New("conversion webhook for storage.deckhouse.io/v1alpha1, Kind=CephClusterConnection failed"))
	forbidden := apierrors.NewForbidden(connections, "", errors.New("test"))
	for _, tt := range []struct {
		name           string
		first, second  error
		wantErr        func(error) bool
		wantCalls      int
		cancelledByRun bool
	}{
		{name: "readable", wantCalls: 1},
		{name: "conversion error", first: conversionFailed, wantCalls: 2},
		{name: "too many requests", first: apierrors.NewTooManyRequests("storage is (re)initializing", 1), wantCalls: 2},
		{name: "timeout", first: apierrors.NewTimeoutError("request did not complete", 1), wantCalls: 2},
		{name: "server timeout", first: apierrors.NewServerTimeout(connections, "list", 1), wantCalls: 2},
		{
			name: "both unreadable", first: apierrors.NewTimeoutError("request did not complete", 1), second: conversionFailed, wantCalls: 2,
			wantErr: func(err error) bool { return errors.Is(err, ErrConversionUnavailable) },
		},
		{name: "another error", first: forbidden, wantCalls: 1, wantErr: apierrors.IsForbidden},
		{name: "another error of the second version", first: conversionFailed, second: forbidden, wantCalls: 2, wantErr: apierrors.IsForbidden},
		{
			name: "the hook is stopped", first: context.Canceled, wantCalls: 1, cancelledByRun: true,
			wantErr: func(err error) bool {
				return errors.Is(err, context.Canceled) && !errors.Is(err, ErrConversionUnavailable)
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			err := readAnyVersion(ctx, func(string) error {
				calls++
				if tt.cancelledByRun {
					cancel()
				}
				if calls == 1 {
					return tt.first
				}
				return tt.second
			})
			if calls != tt.wantCalls {
				t.Errorf("%d reads, want %d", calls, tt.wantCalls)
			}
			if tt.wantErr == nil && err != nil || tt.wantErr != nil && !tt.wantErr(err) {
				t.Errorf("error %v", err)
			}
		})
	}
}

func TestVSClassesWithUnreadableConnections(t *testing.T) {
	class := func(name, migrated string) *snapv1.VolumeSnapshotClass {
		vsClass := &snapv1.VolumeSnapshotClass{
			ObjectMeta: metav1.ObjectMeta{Name: name}, Driver: "rbd.csi.ceph.com",
			Parameters: map[string]string{CSISnapshotterSecretNameKey: "csi-ceph", VSClassParametersClusterIDKey: "id"},
		}
		if migrated != "" {
			vsClass.Labels = map[string]string{testMigratedLabel: migrated}
		}
		return vsClass
	}
	unavailable := apierrors.NewInternalError(errors.New("conversion webhook for storage.deckhouse.io/v1alpha1 failed"))
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "cephclusterconnections"}, "", errors.New("test"))
	for _, tt := range []struct {
		name      string
		class     *snapv1.VolumeSnapshotClass
		listErr   error
		wantErr   bool
		wantReads int
	}{
		{name: "nothing to migrate", class: class("done", LabelValueTrue), listErr: unavailable},
		{name: "a class to migrate", class: class("pending", ""), listErr: unavailable, wantReads: 2},
		{name: "a class without a connection", class: class("orphan", LabelValueFalse), listErr: unavailable, wantReads: 2},
		{name: "another error", class: class("pending", ""), listErr: forbidden, wantErr: true, wantReads: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := snapv1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			reads := 0
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.class).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*unstructured.UnstructuredList); ok {
						reads++
						return tt.listErr
					}
					return cl.List(ctx, list, opts...)
				},
				Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
					t.Error("the class is changed without the connections")
					return nil
				},
			}).Build()
			err := MigrateVSClassesAndVSContentsToNewSecret(t.Context(), cl, testMigratedLabel, "csi-", "csi-ceph-secret-for-", "test")
			if (err != nil) != tt.wantErr {
				t.Fatalf("error %v, want an error: %v", err, tt.wantErr)
			}
			if reads != tt.wantReads {
				t.Errorf("%d reads of the connections, want %d", reads, tt.wantReads)
			}
		})
	}
}
