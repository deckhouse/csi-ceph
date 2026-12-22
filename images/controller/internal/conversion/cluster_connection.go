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

// The spec of a CephClusterConnection is the same in both versions.

func clusterConnectionUp(fields map[string]any, annotations map[string]string) error {
	dropLegacyAnnotations(annotations)
	spec, _ := fields["spec"].(map[string]any)
	userKey, _ := spec["userKey"].(string)
	return statusUp(fields, annotations, userKey)
}

func clusterConnectionDown(fields map[string]any, annotations map[string]string) error {
	statusDown(fields, annotations)
	dropLegacyAnnotations(annotations)
	return nil
}
