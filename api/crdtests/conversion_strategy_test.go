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

package crdtests

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/deckhouse/sds-common-lib/crdtest"
)

// The controller configures the conversion only after it starts. Until then the
// shipped CRDs have to refuse v1alpha2 objects: with the None strategy they
// would be stored as v1alpha1 without the fields that v1alpha1 does not have.
func TestV1alpha2IsRefusedBeforeControllerStarts(t *testing.T) {
	// envtest drops spec.conversion from the CRDs it installs, so the test
	// creates them itself.
	env, err := crdtest.Start(crdtest.Options{CRDPaths: []string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	ctx := t.Context()

	for _, tt := range []struct{ plural, kind, stored, converted string }{
		{
			plural:    "cephclusterconnections",
			kind:      "CephClusterConnection",
			stored:    `{"clusterID":"cluster","monitors":["10.0.0.1:6789"],"userID":"admin","userKey":"test-key"}`,
			converted: `{"clusterID":"cluster","monitors":["10.0.0.1:6789"],"userID":"admin","userKey":"test-key"}`,
		},
		{
			plural:    "cephstorageclasses",
			kind:      "CephStorageClass",
			stored:    `{"clusterConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","rbd":{"pool":"rbd","defaultFSType":"ext4"}}`,
			converted: `{"storageConnectionName":"ceph","reclaimPolicy":"Delete","type":"RBD","pool":"rbd","fsType":"ext4"}`,
		},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			raw, err := os.ReadFile("../../crds/storage.deckhouse.io_" + tt.plural + ".yaml")
			if err != nil {
				t.Fatal(err)
			}
			crd := &unstructured.Unstructured{}
			if err := yaml.Unmarshal(raw, &crd.Object); err != nil {
				t.Fatal(err)
			}
			if err := env.Client.Create(ctx, crd); err != nil {
				t.Fatal(err)
			}

			object := func(version, name, spec string) *unstructured.Unstructured {
				t.Helper()
				obj := &unstructured.Unstructured{}
				if err := yaml.Unmarshal([]byte(`{"apiVersion":"storage.deckhouse.io/`+version+`","kind":"`+tt.kind+`","metadata":{"name":"`+name+`"},"spec":`+spec+`}`), &obj.Object); err != nil {
					t.Fatal(err)
				}
				return obj
			}
			// Hooks and informers list the kind before the webhook works.
			for _, version := range []string{"v1alpha1", "v1alpha2"} {
				list := &unstructured.UnstructuredList{}
				list.SetAPIVersion("storage.deckhouse.io/" + version)
				list.SetKind(tt.kind + "List")
				var listErr error
				err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
					listErr = env.Client.List(ctx, list)
					return listErr == nil, nil
				})
				if err != nil {
					t.Fatalf("list the empty kind in %s: %v", version, listErr)
				}
			}

			err = env.Client.Create(ctx, object("v1alpha2", "converted", tt.converted))
			if err == nil || !strings.Contains(err.Error(), "conversion webhook for storage.deckhouse.io/v1alpha2") {
				t.Errorf("create in v1alpha2: got %v, want a conversion webhook error", err)
			}
			refused := object("v1alpha1", "converted", "{}")
			if err := env.Client.Get(ctx, client.ObjectKeyFromObject(refused), refused); !apierrors.IsNotFound(err) {
				t.Errorf("get the refused object: got %v, want NotFound", err)
			}
			if err := env.Client.Create(ctx, object("v1alpha1", "stored", tt.stored)); err != nil {
				t.Errorf("create in v1alpha1: %v", err)
			}
		})
	}
}
