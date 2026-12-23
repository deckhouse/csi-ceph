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
	"encoding/pem"
	"net/http/httptest"
	"reflect"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/deckhouse/sds-common-lib/conversion"
	"github.com/deckhouse/sds-common-lib/crdtest"
)

// Managed fields are tracked per API version, so a manager that applied the
// former fields cannot switch to v1alpha2 in one step.
func TestServerSideApplySwitchesVersionAfterCanonicalFields(t *testing.T) {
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
	old, current := api.Resource(gvr(oldVersion, classes)), api.Resource(gvr(newVersion, classes))
	server := httptest.NewTLSServer(routes())
	t.Cleanup(server.Close)

	// enableConversion waits for an object with a status to convert.
	const probe = "transition-probe"
	if _, err := old.Create(ctx, object(t, oldVersion, classes, probe, `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","rbd":{"pool":"p","defaultFSType":"xfs"}}`), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	patch(t, old, probe, `{"status":`+oldStatus+`}`, "status")
	url, ca := server.URL+conversion.Path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	enableConversion(t, api, classes, url, ca)
	installConversionPolicy(t, kubernetes.NewForConfigOrDie(env.Config))
	waitFor(t, "the admission policy", func() bool {
		_, err := current.Patch(ctx, probe, types.MergePatchType, annotationPatch(legacyRBD, "{}"), metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
		return apierrors.IsForbidden(err)
	})

	for _, tt := range []transition{
		{
			name:      "former-connection",
			former:    `{"clusterConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","rbd":{"pool":"p","defaultFSType":"xfs"}}`,
			canonical: `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","rbd":{"pool":"p","defaultFSType":"xfs"}}`,
			current:   `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","pool":"p","fsType":"xfs"}`,
			rejected:  apierrors.IsInvalid,
		},
		{
			name:      "former-connection-cephfs",
			former:    `{"clusterConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"}}`,
			canonical: `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"}}`,
			current:   `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"}}`,
			rejected:  apierrors.IsInvalid,
		},
		{
			name:      "authentication-name",
			former:    `{"storageConnectionName":"ceph","clusterAuthenticationName":"auth","reclaimPolicy":"Delete","type":"RBD","rbd":{"pool":"p","defaultFSType":"xfs"}}`,
			canonical: `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","rbd":{"pool":"p","defaultFSType":"xfs"}}`,
			current:   `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","pool":"p","fsType":"xfs"}`,
			rejected:  apierrors.IsForbidden,
		},
		{
			name:      "cephfs-with-rbd",
			former:    `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"},"rbd":{"defaultFSType":"ext4"}}`,
			canonical: `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"}}`,
			current:   `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs"}}`,
			rejected:  apierrors.IsForbidden,
		},
		{
			name:      "canonical-connection",
			canonical: `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","rbd":{"pool":"p","defaultFSType":"xfs"}}`,
			current:   `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","pool":"p","fsType":"xfs"}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) { tt.check(t, api, classes) })
	}

	connection := `{"clusterID":"id","monitors":["10.0.0.1:6789"],"userID":"admin","userKey":"` + testUserKey + `"}`
	connectionClient := api.Resource(gvr(oldVersion, connections))
	if _, err := connectionClient.Create(ctx, object(t, oldVersion, connections, probe, connection), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	patch(t, connectionClient, probe, `{"status":`+oldStatus+`}`, "status")
	enableConversion(t, api, connections, url, ca)
	t.Run("connection", func(t *testing.T) {
		transition{name: "connection", canonical: connection, current: connection}.check(t, api, connections)
	})
}

// transition is a manifest on its way to v1alpha2. An empty former means that
// the manifest needs only the new version.
type transition struct {
	name, former, canonical, current string
	rejected                         func(error) bool
}

func (tt transition) check(t *testing.T, api dynamic.Interface, resource string) {
	t.Helper()
	ctx := t.Context()
	old, current := api.Resource(gvr(oldVersion, resource)), api.Resource(gvr(newVersion, resource))
	apply := func(client dynamic.ResourceInterface, version, spec string) (*unstructured.Unstructured, error) {
		return client.Apply(ctx, tt.name, object(t, version, resource, tt.name, spec), metav1.ApplyOptions{FieldManager: "kubectl"})
	}
	if tt.former != "" {
		former, err := apply(old, oldVersion, tt.former)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := apply(current, newVersion, tt.current); !tt.rejected(err) {
			t.Fatalf("direct switch to v1alpha2: unexpected result: %v", err)
		}
		unchanged, err := old.Get(ctx, tt.name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(unchanged.Object, former.Object) {
			t.Fatal("the rejected apply changed the object")
		}
	}

	moved, err := apply(old, oldVersion, tt.canonical)
	if err != nil {
		t.Fatalf("apply the canonical fields in v1alpha1: %v", err)
	}
	switched, err := apply(current, newVersion, tt.current)
	if err != nil {
		t.Fatalf("switch to v1alpha2: %v", err)
	}
	stored, err := old.Get(ctx, tt.name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if switched.GetGeneration() != moved.GetGeneration() || !reflect.DeepEqual(stored.Object["spec"], moved.Object["spec"]) {
		t.Fatal("switching the version changed the spec")
	}
	repeated, err := apply(current, newVersion, tt.current)
	if err != nil {
		t.Fatal(err)
	}
	if repeated.GetResourceVersion() != switched.GetResourceVersion() {
		t.Fatalf("repeated apply is not a no-op: resourceVersion %s -> %s", switched.GetResourceVersion(), repeated.GetResourceVersion())
	}
}
