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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"

	"sigs.k8s.io/yaml"
)

func TestCephStorageClassDocRuSync(t *testing.T) {
	const (
		crdFile   = "../../crds/storage.deckhouse.io_cephstorageclasses.yaml"
		docRuFile = "../../crds/doc-ru-storage.deckhouse.io_cephstorageclasses.yaml"
	)

	crdVersions := loadCRDVersionSchemas(t, crdFile)
	docRuVersions := loadCRDVersionSchemas(t, docRuFile)

	crdNames := sortedKeys(crdVersions)
	docRuNames := sortedKeys(docRuVersions)
	if !slices.Equal(crdNames, docRuNames) {
		t.Fatalf("version sets differ: crd=%v, doc-ru=%v", crdNames, docRuNames)
	}
	for _, want := range []string{"v1alpha1", "v1alpha2"} {
		if _, ok := crdVersions[want]; !ok {
			t.Fatalf("expected version %q in %s, got %v", want, crdFile, crdNames)
		}
	}

	for _, version := range crdNames {
		t.Run(version, func(t *testing.T) {
			crdSchema := crdVersions[version]
			docRuSchema := docRuVersions[version]

			rootDesc, _ := docRuSchema["description"].(string)
			if strings.TrimSpace(rootDesc) == "" || !containsCyrillic(rootDesc) {
				t.Errorf("%s (%s): openAPIV3Schema.description must be a non-empty Russian string, got %q", docRuFile, version, rootDesc)
			}

			crdPaths := collectSchemaPropertyDescriptions(t, crdSchema)
			docRuPaths := collectSchemaPropertyDescriptions(t, docRuSchema)

			for _, p := range sortedKeys(crdPaths) {
				desc, ok := docRuPaths[p]
				if !ok {
					t.Errorf("%s (%s): missing property path %q", docRuFile, version, p)
					continue
				}
				if strings.TrimSpace(desc) == "" {
					t.Errorf("%s (%s): property %q has empty description", docRuFile, version, p)
				} else if !containsCyrillic(desc) {
					t.Errorf("%s (%s): property %q description is not in Russian: %q", docRuFile, version, p, desc)
				}
			}
			for _, p := range sortedKeys(docRuPaths) {
				if _, ok := crdPaths[p]; !ok {
					t.Errorf("%s (%s): unexpected or misnested property path %q not present in CRD schema", docRuFile, version, p)
				}
			}
		})
	}
}

func loadCRDVersionSchemas(t *testing.T, path string) map[string]map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse YAML %s: %v", path, err)
	}
	spec, ok := doc["spec"].(map[string]any)
	if !ok {
		t.Fatalf("%s: missing spec object", path)
	}
	versions, ok := spec["versions"].([]any)
	if !ok {
		t.Fatalf("%s: missing spec.versions list", path)
	}
	out := make(map[string]map[string]any, len(versions))
	for _, item := range versions {
		v, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("%s: spec.versions entry is not a map", path)
		}
		name, ok := v["name"].(string)
		if !ok || name == "" {
			t.Fatalf("%s: spec.versions entry missing name", path)
		}
		schema, ok := v["schema"].(map[string]any)
		if !ok {
			t.Fatalf("%s (%s): missing schema", path, name)
		}
		openAPI, ok := schema["openAPIV3Schema"].(map[string]any)
		if !ok {
			t.Fatalf("%s (%s): missing openAPIV3Schema", path, name)
		}
		out[name] = openAPI
	}
	return out
}

func collectSchemaPropertyDescriptions(t *testing.T, root map[string]any) map[string]string {
	t.Helper()
	props, ok := root["properties"].(map[string]any)
	if !ok {
		t.Fatalf("openAPIV3Schema missing properties")
	}
	out := make(map[string]string)
	for _, top := range sortedKeys(props) {
		if top != "spec" && top != "status" {
			// Record unexpected top-level entries too so misnested doc-ru keys cannot hide outside spec/status.
			node, _ := props[top].(map[string]any)
			walkPropertyTree(top, node, out)
			continue
		}
		node, ok := props[top].(map[string]any)
		if !ok {
			t.Fatalf("property %q is not a map", top)
		}
		walkPropertyTree(top, node, out)
	}
	return out
}

func walkPropertyTree(prefix string, node map[string]any, out map[string]string) {
	if node == nil {
		out[prefix] = ""
		return
	}
	desc, _ := node["description"].(string)
	out[prefix] = desc

	if childProps, ok := node["properties"].(map[string]any); ok {
		for _, k := range sortedKeys(childProps) {
			child, _ := childProps[k].(map[string]any)
			walkPropertyTree(prefix+"."+k, child, out)
		}
	}
	if items, ok := node["items"].(map[string]any); ok {
		if itemProps, ok := items["properties"].(map[string]any); ok {
			for _, k := range sortedKeys(itemProps) {
				child, _ := itemProps[k].(map[string]any)
				walkPropertyTree(prefix+"[]."+k, child, out)
			}
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func containsCyrillic(s string) bool {
	for _, r := range s {
		if unicode.In(r, unicode.Cyrillic) {
			return true
		}
	}
	return false
}
