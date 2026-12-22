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
	"os"
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"helm.sh/helm/v3/pkg/releaseutil"
	"sigs.k8s.io/yaml"
)

func TestAdmissionPolicies(t *testing.T) {
	for _, version := range deckhouseVersions {
		for _, ha := range []bool{false, true} {
			name := version + "/single"
			if ha {
				name = version + "/HA"
			}
			t.Run(name, func(t *testing.T) {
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
				global["deckhouseVersion"], global["highAvailability"] = version, ha
				caps := chartutil.DefaultCapabilities.Copy()
				caps.APIVersions = append(caps.APIVersions, "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy")
				rv, err := chartutil.ToRenderValues(c, values, chartutil.ReleaseOptions{Name: "csi-ceph", Namespace: namespace, IsInstall: true}, caps)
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
				policies, bindings := 0, 0
				for _, obj := range objects {
					switch obj["kind"] {
					case "ValidatingAdmissionPolicy":
						policies++
					case "ValidatingAdmissionPolicyBinding":
						bindings++
					}
				}
				if policies != 3 || bindings != 3 {
					t.Fatalf("policies=%d bindings=%d", policies, bindings)
				}
				for _, name := range []string{"d8-csi-ceph-storage-class-guard", "d8-csi-ceph-cephstorageclasses-name-conflict", "d8-csi-ceph-conversion-markers"} {
					policy := find(t, objects, "ValidatingAdmissionPolicy", name)
					if policy["apiVersion"] != "admissionregistration.k8s.io/v1" || field(policy, "spec", "failurePolicy") != "Fail" {
						t.Fatalf("invalid policy %s", name)
					}
					validations := field(policy, "spec", "validations").([]any)
					if validations[0].(object)["reason"] != "Forbidden" {
						t.Fatalf("policy %s must return 403", name)
					}
					binding := find(t, objects, "ValidatingAdmissionPolicyBinding", name)
					if field(binding, "spec", "policyName") != name || field(binding, "spec", "validationActions").([]any)[0] != "Deny" {
						t.Fatalf("invalid binding %s", name)
					}
				}
				controller := find(t, objects, "Deployment", "controller")
				service := find(t, objects, "Service", "controller-metrics")
				if field(service, "spec", "selector", "app") != field(controller, "spec", "template", "metadata", "labels", "app") {
					t.Fatal("metrics service does not select controller")
				}
				ports := field(service, "spec", "ports").([]any)
				if len(ports) != 1 || ports[0].(object)["targetPort"] != "https-metrics" {
					t.Fatal("unexpected metrics ports")
				}
				conditions := map[string]string{}
				for _, condition := range field(find(t, objects, "ValidatingAdmissionPolicy", "d8-csi-ceph-storage-class-guard"), "spec", "matchConditions").([]any) {
					conditions[condition.(object)["name"].(string)] = condition.(object)["expression"].(string)
				}
				for _, want := range []string{"cephfs.csi.ceph.com", "rbd.csi.ceph.com"} {
					if !strings.Contains(conditions["module-provisioner"], want) {
						t.Fatalf("guard policy lacks provisioner %s", want)
					}
				}
				for _, want := range []string{"system:serviceaccount:d8-csi-ceph:controller", "system:serviceaccount:d8-system:deckhouse"} {
					if !strings.Contains(conditions["non-exempt-user"], want) {
						t.Fatalf("guard policy does not exempt %s", want)
					}
				}
				rule := field(find(t, objects, "ValidatingAdmissionPolicy", "d8-csi-ceph-cephstorageclasses-name-conflict"), "spec", "matchConstraints", "resourceRules").([]any)[0].(object)
				if versions := rule["apiVersions"].([]any); len(versions) != 1 || versions[0] != "*" {
					t.Fatalf("name conflict policy covers only %v", versions)
				}
				conflict := field(find(t, objects, "ValidatingAdmissionPolicy", "d8-csi-ceph-cephstorageclasses-name-conflict"), "spec", "validations").([]any)[0].(object)["expression"].(string)
				for _, want := range []string{"cephfs.csi.ceph.com", "rbd.csi.ceph.com"} {
					if !strings.Contains(conflict, want) {
						t.Fatalf("name conflict policy lacks %s", want)
					}
				}
			})
		}
	}
}
