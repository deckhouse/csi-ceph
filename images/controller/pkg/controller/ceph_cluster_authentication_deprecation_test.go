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

package controller

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"

	storagev1alpha1 "github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/sds-common-lib/logger"
)

type recordedWarnings []string

func (r *recordedWarnings) HandleWarningHeaderWithContext(_ context.Context, _ int, _ string, message string) {
	*r = append(*r, message)
}

func TestDropOwnDeprecationWarningPassesOtherWarnings(t *testing.T) {
	var got recordedWarnings
	cfg := &rest.Config{WarningHandler: rest.NoWarnings{}}
	DropOwnDeprecationWarning(cfg, &got)

	if cfg.WarningHandler != nil {
		t.Fatalf("WarningHandler = %T, want nil so that WarningHandlerWithContext is used", cfg.WarningHandler)
	}
	for _, message := range []string{CephClusterAuthenticationDeprecationWarning, "unknown field \"spec.foo\"", CephClusterAuthenticationDeprecationWarning + " "} {
		cfg.WarningHandlerWithContext.HandleWarningHeaderWithContext(context.Background(), 299, "", message)
	}

	want := recordedWarnings{"unknown field \"spec.foo\"", CephClusterAuthenticationDeprecationWarning + " "}
	if !slices.Equal(got, want) {
		t.Errorf("passed warnings = %q, want %q", got, want)
	}
}

func TestCephClusterAuthenticationCRDCarriesTheDroppedWarning(t *testing.T) {
	f, err := os.Open("../../../../crds/storage.deckhouse.io_cephclusterauthentications.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.NewYAMLOrJSONDecoder(f, 4096).Decode(&crd); err != nil {
		t.Fatal(err)
	}
	if len(crd.Spec.Versions) != 1 {
		t.Fatalf("versions = %d, want 1", len(crd.Spec.Versions))
	}
	v := crd.Spec.Versions[0]
	if !v.Deprecated || v.DeprecationWarning == nil || *v.DeprecationWarning != CephClusterAuthenticationDeprecationWarning {
		t.Errorf("version %s: deprecated=%v warning=%v, want true and %q", v.Name, v.Deprecated, v.DeprecationWarning, CephClusterAuthenticationDeprecationWarning)
	}
}

func TestDeprecatedResourceCollector(t *testing.T) {
	cl := newStatusTestClient(t,
		&storagev1alpha1.CephClusterAuthentication{ObjectMeta: metav1.ObjectMeta{Name: "auth-a"}},
		&storagev1alpha1.CephClusterAuthentication{ObjectMeta: metav1.ObjectMeta{Name: "auth-b"}},
	)

	notElected := DeprecatedResourceCollector{Reader: cl, Elected: make(chan struct{}), Log: logger.NewNop()}
	if n := testutil.CollectAndCount(notElected); n != 0 {
		t.Errorf("a replica that is not the leader reported %d series, want none", n)
	}

	elected := make(chan struct{})
	close(elected)
	leader := DeprecatedResourceCollector{Reader: cl, Elected: elected, Log: logger.NewNop()}
	expected := `
# HELP csi_ceph_deprecated_resource 1 for every resource of a kind the module deprecated and will remove.
# TYPE csi_ceph_deprecated_resource gauge
csi_ceph_deprecated_resource{kind="CephClusterAuthentication",name="auth-a"} 1
csi_ceph_deprecated_resource{kind="CephClusterAuthentication",name="auth-b"} 1
`
	if err := testutil.CollectAndCompare(leader, strings.NewReader(expected)); err != nil {
		t.Error(err)
	}

	empty := DeprecatedResourceCollector{Reader: newStatusTestClient(t), Elected: elected, Log: logger.NewNop()}
	if n := testutil.CollectAndCount(empty); n != 0 {
		t.Errorf("a cluster without CephClusterAuthentications reported %d series, want none", n)
	}
}
