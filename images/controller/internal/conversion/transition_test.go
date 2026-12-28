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
	"reflect"
	"testing"

	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// Managed fields are tracked per API version, so a manager that applied the
// former fields cannot switch to v1alpha2 in one step.
func TestServerSideApplySwitchesVersionAfterCanonicalFields(t *testing.T) {
	m := startMigrationEnv(t)
	ctx := t.Context()
	api := m.api
	for _, resource := range []string{classes, connections} {
		m.enableConversion(t, resource)
	}
	const probe = "transition-probe"
	if _, err := m.resource(newVersion, classes).Create(ctx, object(t, newVersion, classes, probe, probeSpecs[classes]), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	installConversionPolicy(t, m.core)
	waitFor(t, "the admission policy", func() bool {
		_, err := m.resource(newVersion, classes).Patch(ctx, probe, types.MergePatchType, annotationPatch(legacyRBD, "{}"), metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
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
			name:      "data-pool",
			former:    `{"clusterConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","rbd":{"pool":"p","dataPool":"data","defaultFSType":"xfs"}}`,
			canonical: `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","rbd":{"pool":"p","dataPool":"data","defaultFSType":"xfs"}}`,
			current:   `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","pool":"p","dataPool":"data","fsType":"xfs"}`,
			rejected:  apierrors.IsInvalid,
		},
		{
			name:      "data-pool-cephfs",
			former:    `{"clusterConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs","dataPool":"data"}}`,
			canonical: `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs","dataPool":"data"}}`,
			current:   `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"CephFS","cephFS":{"fsName":"fs","dataPool":"data"}}`,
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

	connection := probeSpecs[connections]
	t.Run("connection", func(t *testing.T) {
		transition{name: "connection", canonical: connection, current: connection}.check(t, api, connections)
	})
}

// A rollback to the transition release makes v1alpha1 the storage version again
// and rewrites nothing.
func TestStorageRollback(t *testing.T) {
	m := startMigrationEnv(t)
	ctx := t.Context()
	for _, resource := range []string{classes, connections} {
		t.Run(resource, func(t *testing.T) {
			old, current := m.resource(oldVersion, resource), m.resource(newVersion, resource)
			m.useLegacyStorage(t, resource)
			m.enableConversion(t, resource)
			created := map[string]*unstructured.Unstructured{}
			for _, o := range storedObjects {
				if o.resource != resource || o.lax {
					continue
				}
				if _, err := old.Create(ctx, object(t, oldVersion, resource, o.name, o.spec), metav1.CreateOptions{}); err != nil {
					t.Fatalf("create %s: %s", o.name, apierrors.ReasonForError(err))
				}
				patch(t, old, o.name, `{"status":`+o.status+`}`, "status")
				created[o.name] = get(t, old, o.name)
			}
			m.moveToV1alpha2(t, resource)
			checkpoint := m.updateCRD(t, resource, func(crd *extv1.CustomResourceDefinition) {
				crd.Annotations = map[string]string{rewriteAnnotation: rewriteID(crd)}
			})
			if needsRewrite(checkpoint) {
				t.Fatal("a completed rewrite must not repeat")
			}

			// GET reads etcd. LIST may come from the watch cache, which keeps
			// objects converted before the webhook went away.
			readable := func(client dynamic.ResourceInterface) bool {
				t.Helper()
				m.offline.Store(true)
				defer m.offline.Store(false)
				failed := 0
				for name := range created {
					if _, err := client.Get(ctx, name, metav1.GetOptions{}); err != nil {
						failed++
					}
				}
				if failed != 0 && failed != len(created) {
					t.Fatalf("%d of %d objects need conversion", failed, len(created))
				}
				return failed == 0
			}
			requireSpecs := func() {
				t.Helper()
				for name, before := range created {
					requireUnchanged(t, before, get(t, old, name))
				}
			}
			rollForward := func() {
				t.Helper()
				// The CRD change invalidates the checkpoint of the first upgrade.
				crd := m.setStorage(t, resource, newVersion)
				if !needsRewrite(crd) {
					t.Fatal("rolling forward must repeat the rewrite")
				}
				m.waitEncoder(t, resource)
				if err := (&migrator{crds: m.crds, objects: m.api}).rewrite(ctx, crd); err != nil {
					t.Fatal(err)
				}
				requireSpecs()
				if !readable(current) {
					t.Fatal("rolling forward left objects in v1alpha1")
				}
			}

			m.setStorage(t, resource, oldVersion)
			m.waitEncoder(t, resource)
			requireSpecs()
			if readable(old) || !readable(current) {
				t.Fatal("the rollback itself must leave the objects stored as v1alpha2")
			}
			rollForward()

			// A no-op patch of every object rewrites them back.
			m.setStorage(t, resource, oldVersion)
			m.waitEncoder(t, resource)
			for name := range created {
				patch(t, old, name, `{}`)
			}
			requireSpecs()
			if !readable(old) || readable(current) {
				t.Fatal("objects are not stored as v1alpha1 after the patch")
			}
			rollForward()
		})
	}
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
