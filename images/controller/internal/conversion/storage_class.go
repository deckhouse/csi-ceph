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

import "github.com/deckhouse/csi-ceph/api/v1alpha2"

// defaultFSType is the default the v1alpha1 schema sets for
// spec.rbd.defaultFSType. v1alpha2 has no schema default: spec.fsType belongs
// to the RBD type only, and a default would set it on CephFS classes as well.
const defaultFSType = "ext4"

type connectionReference struct {
	StorageConnectionName *string `json:"storageConnectionName,omitempty"`
	ClusterConnectionName *string `json:"clusterConnectionName,omitempty"`
}

// name is the connection the controller uses, see
// v1alpha1.CephStorageClassSpec.ConnectionName.
func (r connectionReference) name() string {
	if r.StorageConnectionName != nil && *r.StorageConnectionName != "" {
		return *r.StorageConnectionName
	}
	if r.ClusterConnectionName != nil {
		return *r.ClusterConnectionName
	}
	return ""
}

type rbdSection struct {
	DefaultFSType *string `json:"defaultFSType,omitempty"`
	Pool          *string `json:"pool,omitempty"`
	DataPool      *string `json:"dataPool,omitempty"`
}

func storageClassUp(fields map[string]any, annotations map[string]string) error {
	dropLegacyAnnotations(annotations)
	if spec, ok := fields["spec"].(map[string]any); ok {
		if err := connectionReferenceUp(spec, annotations); err != nil {
			return err
		}
		if name := optionalString(spec, "clusterAuthenticationName"); name != nil {
			annotations[legacyClusterAuthenticationName] = *name
		}
		delete(spec, "clusterAuthenticationName")
		if err := rbdUp(spec, annotations); err != nil {
			return err
		}
	}
	return statusUp(fields, annotations, "")
}

func storageClassDown(fields map[string]any, annotations map[string]string) error {
	if spec, ok := fields["spec"].(map[string]any); ok {
		connectionReferenceDown(spec, annotations)
		if name, present := annotations[legacyClusterAuthenticationName]; present {
			spec["clusterAuthenticationName"] = name
		}
		rbdDown(spec, annotations)
	}
	statusDown(fields, annotations)
	dropLegacyAnnotations(annotations)
	return nil
}

func connectionReferenceUp(spec map[string]any, annotations map[string]string) error {
	reference := connectionReference{
		StorageConnectionName: optionalString(spec, "storageConnectionName"),
		ClusterConnectionName: optionalString(spec, "clusterConnectionName"),
	}
	delete(spec, "clusterConnectionName")
	if reference.ClusterConnectionName == nil {
		return nil
	}
	spec["storageConnectionName"] = reference.name()
	return encodeAnnotation(annotations, legacyConnection, reference)
}

func connectionReferenceDown(spec map[string]any, annotations map[string]string) {
	var reference connectionReference
	if !decodeAnnotation(annotations, legacyConnection, &reference) {
		return
	}
	// The annotation says which fields held the connection, not which
	// connection it is.
	if name := optionalString(spec, "storageConnectionName"); name == nil || *name != reference.name() {
		return
	}
	delete(spec, "storageConnectionName")
	setOptionalString(spec, "storageConnectionName", reference.StorageConnectionName)
	setOptionalString(spec, "clusterConnectionName", reference.ClusterConnectionName)
}

func rbdUp(spec map[string]any, annotations map[string]string) error {
	raw, ok := spec["rbd"].(map[string]any)
	if !ok {
		return nil
	}
	delete(spec, "rbd")
	rbd := rbdSection{
		DefaultFSType: optionalString(raw, "defaultFSType"),
		Pool:          optionalString(raw, "pool"),
		DataPool:      optionalString(raw, "dataPool"),
	}
	if spec["type"] == v1alpha2.CephStorageClassTypeCephFS {
		return encodeAnnotation(annotations, legacyRBD, rbd)
	}
	if rbd.DefaultFSType == nil {
		spec["fsType"] = defaultFSType
	}
	setOptionalString(spec, "fsType", rbd.DefaultFSType)
	setOptionalString(spec, "pool", rbd.Pool)
	setOptionalString(spec, "dataPool", rbd.DataPool)
	return nil
}

func rbdDown(spec map[string]any, annotations map[string]string) {
	rbd := rbdSection{
		DefaultFSType: optionalString(spec, "fsType"),
		Pool:          optionalString(spec, "pool"),
		DataPool:      optionalString(spec, "dataPool"),
	}
	delete(spec, "fsType")
	delete(spec, "pool")
	delete(spec, "dataPool")
	present := rbd.DefaultFSType != nil || rbd.Pool != nil || rbd.DataPool != nil
	if spec["type"] == v1alpha2.CephStorageClassTypeCephFS && !present {
		present = decodeAnnotation(annotations, legacyRBD, &rbd)
	}
	if !present {
		return
	}
	section := map[string]any{"defaultFSType": defaultFSType}
	setOptionalString(section, "defaultFSType", rbd.DefaultFSType)
	setOptionalString(section, "pool", rbd.Pool)
	setOptionalString(section, "dataPool", rbd.DataPool)
	spec["rbd"] = section
}
