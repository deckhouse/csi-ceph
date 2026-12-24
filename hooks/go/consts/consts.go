/*
Copyright 2025 Flant JSC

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

package consts

const (
	ModuleNamespace string = "d8-csi-ceph"
)

var AllowedProvisioners = []string{
	"rbd.csi.ceph.com",
	"cephfs.csi.ceph.com",
}

// CRGVKsForFinalizerRemoval lists CRs from module's crd folder for finalizer removal on module delete.
//
// CephStorageClass and CephClusterAuthentication carry the module's own
// finalizers too, the same as CephClusterConnection: once the controller
// Deployment is gone, nothing else would release them, and module uninstall
// would hang removing the CRDs while they still have CRs with finalizers.
// VolumeSnapshotClasses created by earlier releases still carry the
// StorageClass controller finalizer, which only the controller released.
var CRGVKsForFinalizerRemoval = []CRGVK{
	{Group: "storage.deckhouse.io", Kind: "CephClusterConnection", Namespaced: false, CRDName: "cephclusterconnections.storage.deckhouse.io"},
	{Group: "storage.deckhouse.io", Kind: "CephStorageClass", Namespaced: false, CRDName: "cephstorageclasses.storage.deckhouse.io"},
	{Group: "storage.deckhouse.io", Version: "v1alpha1", Kind: "CephClusterAuthentication", Namespaced: false},
	{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotClass", Namespaced: false},
}

// CRGVK sets either Version or, for a kind with several versions, CRDName: the
// hooks then read the storage version from that CRD.
type CRGVK struct {
	Group      string
	Version    string
	Kind       string
	Namespaced bool
	CRDName    string
}
