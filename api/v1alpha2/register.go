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

// The CRD manifests in crds/ are generated from the types in this package; see
// hack/generate_crds.sh for what runs and why the tools are pinned in
// hack/tools/go.mod rather than in api/go.mod.
//
//go:generate bash ../../hack/generate_crds.sh

// +groupName=storage.deckhouse.io
package v1alpha2

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	CephStorageClassKind = "CephStorageClass"
	APIGroup             = "storage.deckhouse.io"
	APIVersion           = "v1alpha2"

	// StorageRewriteAnnotation records completed rewrite passes for a CRD UID and generation.
	StorageRewriteAnnotation = "csi-ceph.storage.deckhouse.io/v1alpha2-rewrite"
)

// SchemeGroupVersion is group version used to register these objects
var (
	SchemeGroupVersion = schema.GroupVersion{
		Group:   APIGroup,
		Version: APIVersion,
	}
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	AddToScheme   = SchemeBuilder.AddToScheme
)

// Adds the list of known types to Scheme.
func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(SchemeGroupVersion,
		&CephStorageClass{},
		&CephStorageClassList{},
		&CephClusterConnection{},
		&CephClusterConnectionList{},
	)
	metav1.AddToGroupVersion(scheme, SchemeGroupVersion)
	return nil
}
