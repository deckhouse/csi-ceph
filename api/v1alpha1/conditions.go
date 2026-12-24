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

// Condition types published in status.conditions.
//
// These follow the Kubernetes API conventions for typical status properties:
// https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#typical-status-properties
const (
	// ConditionTypeReady reports whether the controller has fully reconciled
	// the resource:
	//
	//   - True    every object the resource owns is in place;
	//   - False   a reconcile pass failed, see the condition message;
	//   - Unknown a CephClusterConnection waits for the probe of its changed spec.
	//
	// What "every object" covers is per kind and is documented in the CRD: the
	// StorageClass and the VolumeSnapshotClass for CephStorageClass, the secret,
	// the CSI ConfigMap entry and the answer of the monitors for
	// CephClusterConnection.
	//
	// The condition is absent until the controller has produced its first
	// verdict.
	//
	// It matches the aggregate Ready condition used across the storage
	// modules; the shared helpers live in
	// github.com/deckhouse/sds-common-lib/conditions.
	ConditionTypeReady = "Ready"

	// ConditionTypeDeprecated reports that the resource kind is superseded and
	// should be migrated away from. It is only published on
	// CephClusterAuthentication, which CephClusterConnection replaced.
	ConditionTypeDeprecated = "Deprecated"

	// ConditionTypeClusterConfigConflict reports whether the volumes created
	// through a CephClusterConnection can rely on the config.json entry of its
	// clusterID. ceph-csi keeps one entry per clusterID, and it serves the
	// user of one connection to RBD and the subvolume group of one connection
	// to CephFS:
	//
	//   - True  some volumes of this connection need another user or
	//     subvolume group than the entry holds: an RBD volume then fails to
	//     detach, a CephFS one can no longer be deleted, expanded or
	//     snapshotted; the message names them;
	//   - False every volume of this connection is served by the entry.
	//
	// Only volumes that read the entry count: RBD volumes provisioned without
	// a controller-publish secret of their own, and CephFS volumes that are
	// not static.
	ConditionTypeClusterConfigConflict = "ClusterConfigConflict"

	ConditionTypeConfigApplied = "ConfigApplied"
	ConditionTypeBackendReady  = "BackendReady"

	// ConditionTypeOSDsReachable reports whether an OSD of the RBD pool answered
	// the controller of the module on the last read of the pool, once a minute.
	// The controller runs in the Pod network, so the condition says nothing about
	// the access from the nodes, and it does not affect Ready:
	//
	//   - True    an OSD answered; the others may still be unreachable;
	//   - False   the monitors answered, but the OSD did not in time;
	//   - Unknown the pool could not be read for another reason.
	//
	// A CephClusterConnection sums up the pools of its RBD classes. The condition
	// is absent on a CephFS class and on a connection without RBD classes.
	ConditionTypeOSDsReachable = "OSDsReachable"

	ConditionTypeDeprecatedFieldsInUse = "DeprecatedFieldsInUse"
)

// The condition types each kind publishes.
//
// A condition type that is declared but never written is worse than one that
// does not exist: an absent condition is indistinguishable from "not yet
// evaluated", so an operator waits for a verdict that never comes and an alert
// on it never fires. Keeping each set in one list is what lets a test hold the
// controller to it.
var (
	CephClusterConnectionConditionTypes = []string{
		ConditionTypeReady,
		ConditionTypeConfigApplied,
		ConditionTypeBackendReady,
		ConditionTypeClusterConfigConflict,
		ConditionTypeOSDsReachable,
	}
	CephStorageClassConditionTypes = []string{
		ConditionTypeReady,
		ConditionTypeDeprecatedFieldsInUse,
		ConditionTypeOSDsReachable,
	}
	// CephClusterAuthenticationConditionTypes deliberately omits Ready. The
	// controller does not reconcile this kind towards a desired state — it only
	// marks it as superseded — so there is no readiness to report, and a Ready
	// condition here would be a verdict about nothing.
	CephClusterAuthenticationConditionTypes = []string{
		ConditionTypeDeprecated,
	}
)

// Condition reasons specific to this module. Reasons shared with the other
// storage modules — Reconciled, ReconcileFailed, Pending — come from
// github.com/deckhouse/sds-common-lib/conditions.
const (
	// ReasonSupersededByCephClusterConnection is set on Deprecated=True.
	ReasonSupersededByCephClusterConnection = "SupersededByCephClusterConnection"

	// ReasonPersistentVolumesExist is set on Ready=False of a
	// CephClusterConnection being deleted while PersistentVolumes still need
	// its secret. The deletion goes on by itself once they are gone.
	ReasonPersistentVolumesExist = "PersistentVolumesExist"

	// ReasonVolumeSnapshotContentsExist is set on Ready=False of a
	// CephClusterConnection being deleted while no PersistentVolume but
	// VolumeSnapshotContents still need its secret to delete their snapshots.
	// The deletion goes on by itself once they are gone.
	ReasonVolumeSnapshotContentsExist = "VolumeSnapshotContentsExist"

	// ReasonVolumesNeedOtherSettings is set on ClusterConfigConflict=True.
	ReasonVolumesNeedOtherSettings = "VolumesNeedOtherSettings"

	// ReasonServedByClusterConfig is set on ClusterConfigConflict=False.
	ReasonServedByClusterConfig = "ServedByClusterConfig"

	ReasonClusterConnectionNameDeprecated     = "ClusterConnectionNameDeprecated"
	ReasonClusterAuthenticationNameDeprecated = "ClusterAuthenticationNameDeprecated"
	ReasonNoDeprecatedFields                  = "NoDeprecatedFields"

	// ReasonOSDAnswered is set on OSDsReachable=True. OSDsReachable=False has the
	// shared reason Unreachable.
	ReasonOSDAnswered = "OSDAnswered"

	// ReasonOSDCheckFailed is set on OSDsReachable=Unknown.
	ReasonOSDCheckFailed = "OSDCheckFailed"
)
