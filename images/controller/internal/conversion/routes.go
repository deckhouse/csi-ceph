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
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/deckhouse/sds-common-lib/conversion"
)

const (
	oldVersion = "v1alpha1"
	newVersion = "v1alpha2"
)

func routes() conversion.AnnotatedHandler {
	class := schema.GroupKind{Group: "storage.deckhouse.io", Kind: "CephStorageClass"}
	connection := schema.GroupKind{Group: "storage.deckhouse.io", Kind: "CephClusterConnection"}
	sensitive := []string{"spec.userKey"}
	return conversion.AnnotatedHandler{
		{Kind: class, From: oldVersion, To: newVersion}: {
			Prefix: annotationPrefix, Convert: storageClassUp,
		},
		{Kind: class, From: newVersion, To: oldVersion}: {
			Prefix: annotationPrefix, Convert: storageClassDown,
		},
		{Kind: connection, From: oldVersion, To: newVersion}: {
			Prefix: annotationPrefix, SensitivePaths: sensitive, Convert: clusterConnectionUp,
		},
		{Kind: connection, From: newVersion, To: oldVersion}: {
			Prefix: annotationPrefix, SensitivePaths: sensitive, Convert: clusterConnectionDown,
		},
	}
}
