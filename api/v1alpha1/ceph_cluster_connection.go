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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Ceph cluster connection parameters.
// +k8s:deepcopy-gen=true
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,categories=d8-storage;d8-storage-connections
// +kubebuilder:subresource:status
// +kubebuilder:metadata:labels={"heritage=deckhouse","module=csi-ceph","backup.deckhouse.io/cluster-config=true"}
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].status"
// +kubebuilder:printcolumn:name="Backend",type="string",JSONPath=".status.conditions[?(@.type==\"BackendReady\")].status"
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].reason"
// +kubebuilder:printcolumn:name="Address",type="string",JSONPath=".spec.monitors"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase",priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="The age of this resource"
// +kubebuilder:validation:XValidation:rule="oldSelf == null || (has(self.spec.cephFS) == has(oldSelf.spec.cephFS) && (!has(self.spec.cephFS) || self.spec.cephFS == oldSelf.spec.cephFS))",message="The spec.cephFS field is immutable (cannot be added, removed, or changed)."
// +crd-enricher:crd:minimal=true
// +crd-enricher:crd:preserveUnknownFields=false
type CephClusterConnection struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              CephClusterConnectionSpec    `json:"spec"`
	Status            *CephClusterConnectionStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen=true
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
type CephClusterConnectionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`
	Items           []CephClusterConnection `json:"items"`
}

// +k8s:deepcopy-gen=true
type CephClusterConnectionSpec struct {
	// Ceph cluster FSID/UUID.
	//
	// Use `ceph fsid` to get Ceph cluster FSID/UUID.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="The clusterID field is immutable."
	ClusterID string `json:"clusterID"`

	// List of ceph-mon IP addresses in the format `10.0.0.10:6789`.
	//
	// Use port 6789, and open port 3300 as well when the monitors have msgr2 enabled. If every monitor is listed with
	// port 3300, CephFS volumes are mounted over msgr2: this needs Linux 5.11 or later on the nodes and does not work
	// when the `msCrcData` parameter of the module is `false`.
	Monitors []string `json:"monitors"`

	// Ceph user name.
	UserID string `json:"userID"`

	// Ceph user key.
	//
	// If the caller is not allowed to read the `cephclusterconnections/sensitive` subresource, the API returns `<omitted>` instead of the value.
	// +kubebuilder:validation:MinLength=1
	// +crd-enricher:deckhouse:sensitive-data
	UserKey string `json:"userKey"`

	// CephFS specific parameters (Cluster wide).
	CephFS *CephClusterConnectionSpecCephFS `json:"cephFS,omitempty"`
}

// +k8s:deepcopy-gen=true
type CephClusterConnectionSpecCephFS struct {
	// CephFS subvolume group name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Value is immutable."
	SubvolumeGroup string `json:"subvolumeGroup,omitempty"`
}

// Displays current information about the resources managed by the CephClusterConnection custom resource.
// +k8s:deepcopy-gen=true
type CephClusterConnectionStatus struct {
	// Deprecated. Derived from the `Ready` condition. `Created` while `Ready` is `True`, `Failed` while it is `False`, absent while it is `Unknown`. Read `status.conditions` instead.
	// +kubebuilder:validation:Enum=Failed;Created
	Phase string `json:"phase,omitempty"`

	// Deprecated. Repeats the message of the `Ready` condition.
	Reason string `json:"reason,omitempty"`

	// The value of `metadata.generation` the controller has last acted on. When it trails
	// `metadata.generation`, the controller has not yet processed the latest spec, and the
	// conditions below still describe the previous one.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// The latest observations of the resource state. Condition types: `ConfigApplied`, `BackendReady`, `Ready`, `ClusterConfigConflict`, `OSDsReachable`.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +crd-enricher:unset:items.description
	// +crd-enricher:raw:items.properties.type.description="Condition type. `ConfigApplied` is `True` once the Secret and the CSI ConfigMap entry of the\nconnection are in place. `BackendReady` is `True` when the monitors in `spec.monitors` accepted the\nkey of `spec.userID` and answered a read-only request on the last probe, and `False` with the\nreason `Unreachable` or `AuthenticationFailed` when they did not; the controller probes every 5\nminutes and after a change of the spec, at most once a minute. `Ready` is `True` when both are\n`True`, and otherwise carries the reason of the first that is not; while the connection is being\ndeleted it is `False` with `PersistentVolumesExist` or `VolumeSnapshotContentsExist` as long as\nvolumes or snapshots need its Secret. `ClusterConfigConflict` is `True` when some volumes of the\nconnection need another user or subvolume group than the config.json entry of the cluster holds;\nit does not affect `Ready`. `OSDsReachable` is `True` when an OSD\nof every pool of the `RBD` classes of the connection answered the controller on the last read, once\na minute, `False` with the reason `Unreachable` when the monitors answered and an OSD of a pool did\nnot, and `Unknown` when a pool could not be read for another reason; it does not check the access\nfrom the nodes, does not affect `Ready` and is absent on a connection without `RBD` classes. The condition is absent until the controller has processed the\nresource for the first time."
	// +crd-enricher:raw:items.properties.status.description=Current status of the condition.
	// +crd-enricher:raw:items.properties.observedGeneration.description=The value of `metadata.generation` this condition was set against.
	// +crd-enricher:raw:items.properties.lastTransitionTime.description="Timestamp of the last status transition for this condition. It is not bumped\nwhen only the reason or the message changes."
	// +crd-enricher:raw:items.properties.reason.description="Machine-readable reason for the current status, suitable for log filtering\nand alerting."
	// +crd-enricher:raw:items.properties.message.description=Human-readable explanation of the current status.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen=true
type ClusterConfig struct {
	CephFS    CephFSConfig `json:"cephFS"`
	RBD       RBDConfig    `json:"rbd"`
	ClusterID string       `json:"clusterID"`
	Monitors  []string     `json:"monitors"`
}

// +k8s:deepcopy-gen=true
type CephFSConfig struct {
	SubvolumeGroup             string          `json:"subvolumeGroup,omitempty"`
	KernelMountOptions         string          `json:"kernelMountOptions,omitempty"`
	ControllerPublishSecretRef SecretReference `json:"controllerPublishSecretRef"`
}

// +k8s:deepcopy-gen=true
type RBDConfig struct {
	ControllerPublishSecretRef SecretReference `json:"controllerPublishSecretRef"`
}

// +k8s:deepcopy-gen=true
type SecretReference struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}
