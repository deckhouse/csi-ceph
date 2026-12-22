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

import "encoding/json"

// The annotations hold what v1alpha1 can express and v1alpha2 cannot. They
// exist only on the v1alpha2 representation: the conversion back to v1alpha1
// restores the fields and drops them, so etcd never holds them.
// templates/controller/conversion-markers.yaml lists the same keys.
const (
	annotationPrefix                = "csi-ceph.storage.deckhouse.io/"
	legacyConnection                = annotationPrefix + "legacy-connection"
	legacyClusterAuthenticationName = annotationPrefix + "legacy-cluster-authentication-name"
	legacyRBD                       = annotationPrefix + "legacy-rbd"
	legacyStatus                    = annotationPrefix + "legacy-status"
)

var legacyAnnotations = []string{
	legacyConnection,
	legacyClusterAuthenticationName,
	legacyRBD,
	legacyStatus,
}

func dropLegacyAnnotations(annotations map[string]string) {
	for _, key := range legacyAnnotations {
		delete(annotations, key)
	}
}

func encodeAnnotation(annotations map[string]string, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	annotations[key] = string(raw)
	return nil
}

// decodeAnnotation reports whether the annotation is there and readable. An
// unreadable value was not written by the conversion. It is ignored: a failed
// conversion of one object fails the whole LIST.
func decodeAnnotation(annotations map[string]string, key string, value any) bool {
	raw, present := annotations[key]
	return present && json.Unmarshal([]byte(raw), value) == nil
}

func optionalString(fields map[string]any, key string) *string {
	if value, ok := fields[key].(string); ok {
		return &value
	}
	return nil
}

func setOptionalString(fields map[string]any, key string, value *string) {
	if value != nil {
		fields[key] = *value
	}
}
