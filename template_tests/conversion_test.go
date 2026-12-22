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

package templatetests

import (
	"encoding/base64"
	"os"
	"slices"
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"helm.sh/helm/v3/pkg/releaseutil"
	"sigs.k8s.io/yaml"
)

const (
	webhookCertDir = "/etc/webhook/certs"
	mountPoints    = "../images/controller/mount-points.yaml"
)

var convertedCRDs = []any{"cephclusterconnections.storage.deckhouse.io", "cephstorageclasses.storage.deckhouse.io"}

func TestConversionWebhook(t *testing.T) {
	for _, tt := range []struct {
		name     string
		ha       bool
		replicas float64
	}{{"single", false, 1}, {"HA", true, 2}} {
		t.Run(tt.name, func(t *testing.T) {
			objects := renderFull(t, tt.ha)

			service := find(t, objects, "Service", "webhooks")
			deployment := find(t, objects, "Deployment", "controller")
			if field(service, "metadata", "namespace") != namespace {
				t.Fatalf("the Service is in %v", field(service, "metadata", "namespace"))
			}
			selector := field(service, "spec", "selector").(object)
			labels := field(deployment, "spec", "template", "metadata", "labels").(object)
			for key, value := range selector {
				if labels[key] != value {
					t.Errorf("the Service selects %s=%v, the controller Pod has %v", key, value, labels[key])
				}
			}
			if got := field(deployment, "spec", "replicas"); got != tt.replicas {
				t.Errorf("replicas=%v, want %v", got, tt.replicas)
			}

			port := field(service, "spec", "ports").([]any)[0].(object)
			if port["port"] != float64(443) {
				t.Errorf("the Service port is %v", port["port"])
			}
			container := field(deployment, "spec", "template", "spec", "containers").([]any)[0].(object)
			if !slices.ContainsFunc(container["ports"].([]any), func(p any) bool {
				return p.(object)["name"] == port["targetPort"] || p.(object)["containerPort"] == port["targetPort"]
			}) {
				t.Errorf("the controller has no port %v", port["targetPort"])
			}
			env := map[string]object{}
			for _, e := range container["env"].([]any) {
				env[e.(object)["name"].(string)] = e.(object)
			}
			if env["WEBHOOKS_BIND_ADDRESS"] == nil || env["WEBHOOKS_CERT_DIR"]["value"] != webhookCertDir {
				t.Errorf("webhook environment: %v, %v", env["WEBHOOKS_BIND_ADDRESS"], env["WEBHOOKS_CERT_DIR"])
			}
			if got := field(env["POD_WEBHOOK_CA_CHECKSUM"], "valueFrom", "fieldRef", "fieldPath"); got != "metadata.annotations['checksum/ca']" {
				t.Errorf("POD_WEBHOOK_CA_CHECKSUM reads %v", got)
			}
			if field(deployment, "spec", "template", "metadata", "annotations").(object)["checksum/ca"] == nil {
				t.Error("the Pod has no checksum/ca annotation")
			}
			if field(container, "readinessProbe", "httpGet", "path") != "/readyz" {
				t.Errorf("readiness probe: %v", container["readinessProbe"])
			}
			if !slices.ContainsFunc(container["volumeMounts"].([]any), func(m any) bool { return m.(object)["mountPath"] == webhookCertDir }) {
				t.Errorf("%s is not mounted", webhookCertDir)
			}
			find(t, objects, "PodDisruptionBudget", "controller")

			secret := find(t, objects, "Secret", "webhooks-https-certs")
			for key, value := range map[string]string{"ca.crt": "test-ca", "tls.crt": "test-cert", "tls.key": "test-key"} {
				if field(secret, "data", key) != base64.StdEncoding.EncodeToString([]byte(value)) {
					t.Errorf("Secret key %s does not come from the certificate hook", key)
				}
			}

			crdRules := 0
			for _, r := range find(t, objects, "ClusterRole", "d8:csi-ceph:controller")["rules"].([]any) {
				rule := r.(object)
				if !slices.Contains(rule["resources"].([]any), any("customresourcedefinitions")) {
					continue
				}
				crdRules++
				names, _ := rule["resourceNames"].([]any)
				if !slices.Equal(names, convertedCRDs) || !slices.Equal(rule["verbs"].([]any), []any{"get", "patch"}) {
					t.Errorf("CRD access: %v", rule)
				}
			}
			if crdRules != 1 {
				t.Errorf("%d rules for CRDs", crdRules)
			}

			policy := find(t, objects, "ValidatingAdmissionPolicy", "d8-csi-ceph-conversion-markers")
			rule := field(policy, "spec", "matchConstraints", "resourceRules").([]any)[0].(object)
			if !slices.Equal(rule["apiVersions"].([]any), []any{"v1alpha2"}) || !slices.Equal(rule["resources"].([]any), []any{"cephclusterconnections", "cephstorageclasses"}) {
				t.Errorf("the marker policy matches %v %v", rule["apiVersions"], rule["resources"])
			}
			for _, obj := range objects {
				if obj["kind"] == "ValidatingWebhookConfiguration" || obj["kind"] == "MutatingWebhookConfiguration" {
					t.Errorf("unexpected %v %s", obj["kind"], name(obj))
				}
			}
		})
	}
}

// The controller has a read-only root filesystem, so the image has to carry the
// directory the certificate is mounted on.
func TestControllerImageHasWebhookMountPoint(t *testing.T) {
	raw, err := os.ReadFile(mountPoints)
	if err != nil {
		t.Fatal(err)
	}
	var points struct {
		Dirs []string `json:"dirs"`
	}
	if err := yaml.Unmarshal(raw, &points); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(points.Dirs, webhookCertDir) {
		t.Fatalf("%s has no %s", mountPoints, webhookCertDir)
	}
}

func renderFull(t *testing.T, ha bool) []object {
	t.Helper()
	c, err := loader.LoadDir("..")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("testdata/full-values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	values := object{}
	if err := yaml.Unmarshal(data, &values); err != nil {
		t.Fatal(err)
	}
	global := values["global"].(object)
	global["highAvailability"] = ha
	if ha {
		global["discovery"].(object)["d8SpecificNodeCountByRole"].(object)["master"] = 3
	}
	rv, err := chartutil.ToRenderValues(c, values, chartutil.ReleaseOptions{Name: "csi-ceph", Namespace: namespace, IsInstall: true}, chartutil.DefaultCapabilities)
	if err != nil {
		t.Fatal(err)
	}
	files, err := engine.Render(c, rv)
	if err != nil {
		t.Fatal(err)
	}
	var objects []object
	for file, content := range files {
		if !strings.HasSuffix(file, ".yaml") {
			continue
		}
		for _, manifest := range releaseutil.SplitManifests(content) {
			var obj object
			if err := yaml.Unmarshal([]byte(manifest), &obj); err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			if obj != nil {
				objects = append(objects, obj)
			}
		}
	}
	return objects
}
