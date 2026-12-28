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

package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/storage/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	storagev1alpha1 "github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/config"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/internal"
	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/fsreserve"
	"github.com/deckhouse/sds-common-lib/snapshotclass"
	"github.com/deckhouse/sds-common-lib/storageclass"
)

// volumeSnapshotClassGVK is the GroupVersionKind the snapshotclass engine
// builds and reconciles VolumeSnapshotClasses as.
var volumeSnapshotClassGVK = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotClass"}

var (
	defaultImageFeatures = "layering,exclusive-lock,object-map,fast-diff"
)

// legacyMsgrOption pins the Ceph kernel clients (krbd map / CephFS kernel mount)
// to the msgr1 wire protocol. It is applied only when msCrcData is disabled:
// with ms_crc_data=false the daemons stop emitting the per-frame CRC that the
// kernel client insists on in msgr2 crc-mode ("libceph: bad control crc"), so the
// map/mount times out. msgr1 treats ms_crc_data as a genuinely optional toggle and
// tolerates the CRC-off peer, so the data path keeps working. Delivered via
// ceph-csi's mapOptions (RBD) / kernelMountOptions (CephFS) StorageClass params.
const legacyMsgrOption = "ms_mode=legacy"

// msCrcDataDisabled reports whether the module's msCrcData option is turned off
// (MS_CRC_DATA=="false", case-insensitive). The env is rendered from
// .Values.csiCeph.msCrcData onto the controller Deployment; an unset/other value
// means CRC stays enabled (the safe default) and no ms_mode override is applied.
func msCrcDataDisabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(config.MsCrcDataEnvName)), "false")
}

func ConfigureStorageClass(cephSC *storagev1alpha1.CephStorageClass, controllerNamespace, clusterID string, ignoredLabelPrefixes []string) (*v1.StorageClass, error) {
	provisioner := GetStorageClassProvisioner(cephSC.Spec.Type)
	allowVolumeExpansion := true
	reclaimPolicy := corev1.PersistentVolumeReclaimPolicy(cephSC.Spec.ReclaimPolicy)
	volumeBindingMode := v1.VolumeBindingImmediate

	params, err := GetStoragecClassParams(cephSC, controllerNamespace, clusterID)
	if err != nil {
		return nil, err
	}

	spec := storageclass.Spec{
		Parameters:           params,
		Provisioner:          provisioner,
		ReclaimPolicy:        &reclaimPolicy,
		VolumeBindingMode:    &volumeBindingMode,
		AllowVolumeExpansion: &allowVolumeExpansion,
		Annotations: map[string]string{
			internal.CephStorageClassVolumeSnapshotClassAnnotationKey: cephSC.Name,
		},
	}

	if cephSC.Spec.Type == storagev1alpha1.CephStorageClassTypeRBD {
		spec.MountOptions = storagev1alpha1.DefaultMountOptionsRBD
	}

	return storageclass.Build(cephSC, spec, storageclass.BuildOptions{
		ManagedBy:            StorageClassManagedByValue,
		Finalizer:            CephStorageClassControllerFinalizerName,
		IgnoredLabelPrefixes: ignoredLabelPrefixes,
	}), nil
}

func GetStorageClassProvisioner(cephStorageClasstype string) string {
	provisioner := ""
	switch cephStorageClasstype {
	case storagev1alpha1.CephStorageClassTypeRBD:
		provisioner = CephStorageClassRBDProvisioner
	case storagev1alpha1.CephStorageClassTypeCephFS:
		provisioner = CephStorageClassCephFSProvisioner
	}

	return provisioner
}

func GetStoragecClassParams(cephSC *storagev1alpha1.CephStorageClass, controllerNamespace, clusterID string) (map[string]string, error) {
	// Generate secret name
	secretName := internal.CephClusterConnectionSecretPrefix + cephSC.Spec.ConnectionName()

	params := map[string]string{
		"clusterID": clusterID,
		// Secret parameters for CSI operations (still needed in ceph-csi v3.15.0)
		"csi.storage.k8s.io/provisioner-secret-name":            secretName,
		"csi.storage.k8s.io/provisioner-secret-namespace":       controllerNamespace,
		"csi.storage.k8s.io/node-stage-secret-name":             secretName,
		"csi.storage.k8s.io/node-stage-secret-namespace":        controllerNamespace,
		"csi.storage.k8s.io/controller-expand-secret-name":      secretName,
		"csi.storage.k8s.io/controller-expand-secret-namespace": controllerNamespace,
	}

	crcDisabled := msCrcDataDisabled()

	if cephSC.Spec.Type == storagev1alpha1.CephStorageClassTypeRBD {
		params["imageFeatures"] = defaultImageFeatures
		params["csi.storage.k8s.io/fstype"] = cephSC.Spec.RBD.DefaultFSType
		params["pool"] = cephSC.Spec.RBD.Pool
		if cephSC.Spec.RBD.DataPool != "" {
			params["dataPool"] = cephSC.Spec.RBD.DataPool
		}
		// The external-provisioner copies these into the PV, and the
		// external-attacher then passes that secret to ControllerUnpublish.
		// Without it ceph-csi falls back to the one secret config.json holds
		// per clusterID, which belongs to another CephClusterConnection when
		// several of them point at the same cluster.
		params["csi.storage.k8s.io/controller-publish-secret-name"] = secretName
		params["csi.storage.k8s.io/controller-publish-secret-namespace"] = controllerNamespace
		if crcDisabled {
			// krbd map must use msgr1 when messenger CRC is off (see legacyMsgrOption).
			params["mapOptions"] = legacyMsgrOption
		}

		// A CSI driver never sees the annotations of a StorageClass, so the
		// share of the filesystem to keep for the superuser travels as a
		// parameter. ceph-csi copies the parameters into the volume context,
		// where our patch to mountVolumeToStagePath reads it. Only RBD volumes
		// are formatted by the driver, so this is meaningless for CephFS.
		reservedPercent, err := fsreserve.FromMap(cephSC.Annotations)
		if err != nil {
			return nil, err
		}
		if reservedPercent != fsreserve.Default {
			params[fsreserve.ParameterKey] = strconv.Itoa(reservedPercent)
		}

		skipFsck, err := skipFsckFromAnnotations(cephSC.Annotations)
		if err != nil {
			return nil, err
		}
		if skipFsck {
			params[internal.CephStorageClassSkipFsckAnnotationKey] = "true"
		}
	}

	if cephSC.Spec.Type == storagev1alpha1.CephStorageClassTypeCephFS {
		params["fsName"] = cephSC.Spec.CephFS.FSName
		if cephSC.Spec.CephFS.DataPool != "" {
			// ceph-csi expects the CephFS data pool under the "pool" StorageClass parameter.
			params["pool"] = cephSC.Spec.CephFS.DataPool
		}
		if crcDisabled {
			// CephFS kernel mount must use msgr1 when messenger CRC is off.
			params["kernelMountOptions"] = legacyMsgrOption
		}
	}

	return params, nil
}

func skipFsckFromAnnotations(annotations map[string]string) (bool, error) {
	value := annotations[internal.CephStorageClassSkipFsckAnnotationKey]
	switch strings.TrimSpace(value) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, fmt.Errorf("%s must be \"true\" or \"false\", got %q", internal.CephStorageClassSkipFsckAnnotationKey, value)
	}
}

func validateCephStorageClassSpec(cephSC *storagev1alpha1.CephStorageClass) (bool, string) {
	if cephSC.DeletionTimestamp != nil {
		return true, ""
	}

	var (
		failedMsgBuilder strings.Builder
		validationPassed = true
	)

	failedMsgBuilder.WriteString("Validation of CephStorageClass failed: ")

	if cephSC.Spec.ConnectionName() == "" {
		validationPassed = false
		failedMsgBuilder.WriteString("the spec.storageConnectionName field is empty; ")
	}

	if cephSC.Spec.ReclaimPolicy == "" {
		validationPassed = false
		failedMsgBuilder.WriteString("the spec.reclaimPolicy field is empty; ")
	}

	if cephSC.Spec.Type == "" {
		validationPassed = false
		failedMsgBuilder.WriteString("the spec.type field is empty; ")
	}

	switch cephSC.Spec.Type {
	case storagev1alpha1.CephStorageClassTypeRBD:
		if cephSC.Spec.RBD == nil {
			validationPassed = false
			fmt.Fprintf(&failedMsgBuilder, "CephStorageClass type is %s but the spec.rbd field is empty; ", storagev1alpha1.CephStorageClassTypeRBD)
		} else {
			if cephSC.Spec.RBD.DefaultFSType == "" {
				validationPassed = false
				failedMsgBuilder.WriteString("the spec.rbd.defaultFSType field is empty; ")
			}

			if cephSC.Spec.RBD.Pool == "" {
				validationPassed = false
				failedMsgBuilder.WriteString("the spec.rbd.pool field is empty; ")
			}

			if cephSC.Spec.RBD.DataPool != "" && cephSC.Spec.RBD.DataPool == cephSC.Spec.RBD.Pool {
				validationPassed = false
				failedMsgBuilder.WriteString("the spec.rbd.dataPool field must differ from spec.rbd.pool; ")
			}
		}
	case storagev1alpha1.CephStorageClassTypeCephFS:
		if cephSC.Spec.CephFS == nil {
			validationPassed = false
			fmt.Fprintf(&failedMsgBuilder, "CephStorageClass type is %s but the spec.cephfs field is empty; ", storagev1alpha1.CephStorageClassTypeRBD)
		} else if cephSC.Spec.CephFS.FSName == "" {
			validationPassed = false
			failedMsgBuilder.WriteString("the spec.cephfs.fsName field is empty; ")
		}
	default:
		validationPassed = false
		fmt.Fprintf(&failedMsgBuilder, "the spec.type field is not valid: %s. Allowed values: %s, %s", cephSC.Spec.Type, storagev1alpha1.CephStorageClassTypeRBD, storagev1alpha1.CephStorageClassTypeCephFS)
	}

	return validationPassed, failedMsgBuilder.String()
}

// updateCephStorageClassStatus records the outcome of a reconcile pass.
//
// The Ready condition is the source of truth; phase and reason are derived from
// it and kept for the printer column and for tooling that predates conditions.
//
// reconcileErr is the error the pass returned, or nil on success. msg is the
// human-readable summary the pass produced, which may be empty. A write that
// moves Ready records an Event on the CephStorageClass through recorder, which
// may be nil.
func updateCephStorageClassStatus(
	ctx context.Context,
	cl client.Client,
	recorder conditions.EventRecorder,
	cephSC *storagev1alpha1.CephStorageClass,
	reconcileErr error,
	msg string,
) error {
	// The generation that was actually reconciled. Taken from the object the
	// caller reconciled rather than from the one read inside UpdateStatus: if
	// the spec changed in between, observedGeneration must still point at the
	// generation this verdict is about.
	generation := cephSC.Generation

	cond := readyCondition(generation, reconcileErr, msg)

	return conditions.UpdateStatus(ctx, cl, cephSC, func(sc *storagev1alpha1.CephStorageClass) {
		if sc.Status == nil {
			sc.Status = &storagev1alpha1.CephStorageClassStatus{}
		}
		sc.Status.ObservedGeneration = generation
		conditions.Set(&sc.Status.Conditions, cond)
		conditions.Set(&sc.Status.Conditions, deprecatedFieldsCondition(cephSC))
		sc.Status.Phase = phaseFromReady(sc.Status.Conditions)
		sc.Status.Reason = cond.Message
	}, conditions.WithEvents(recorder, cephStorageClassConditions))
}

func deprecatedFieldsCondition(cephSC *storagev1alpha1.CephStorageClass) metav1.Condition {
	cond := metav1.Condition{
		Type:               storagev1alpha1.ConditionTypeDeprecatedFieldsInUse,
		Status:             metav1.ConditionFalse,
		Reason:             storagev1alpha1.ReasonNoDeprecatedFields,
		Message:            "the spec sets no deprecated fields",
		ObservedGeneration: cephSC.Generation,
	}

	var messages []string
	if cephSC.Spec.ClusterConnectionName != "" {
		cond.Reason = storagev1alpha1.ReasonClusterConnectionNameDeprecated
		messages = append(messages, "spec.clusterConnectionName is the former name of spec.storageConnectionName and keeps working; to move, replace it with spec.storageConnectionName of the same value in one update")
	}
	if cephSC.Spec.ClusterAuthenticationName != "" {
		if len(messages) == 0 {
			cond.Reason = storagev1alpha1.ReasonClusterAuthenticationNameDeprecated
		}
		messages = append(messages, "spec.clusterAuthenticationName is ignored: the Ceph user and key come from the CephClusterConnection; remove the field")
	}
	if len(messages) > 0 {
		cond.Status = metav1.ConditionTrue
		cond.Message = conditions.TruncateMessage(strings.Join(messages, "; "))
	}
	return cond
}

func getClusterConnection(ctx context.Context, cl client.Client, cephSC *storagev1alpha1.CephStorageClass) (*storagev1alpha1.CephClusterConnection, string, error) {
	clusterConnectionName := cephSC.Spec.ConnectionName()
	clusterConnection := &storagev1alpha1.CephClusterConnection{}
	err := cl.Get(ctx, client.ObjectKey{Namespace: cephSC.Namespace, Name: clusterConnectionName}, clusterConnection)
	if k8serr.IsNotFound(err) {
		return nil, "", connectionMissing(clusterConnectionName)
	}
	if err != nil {
		err = fmt.Errorf("[getClusterConnection] CephStorageClass %q: unable to get a CephClusterConnection %q: %w", cephSC.Name, clusterConnectionName, err)
		return nil, "", err
	}

	clusterID := clusterConnection.Spec.ClusterID
	if clusterID == "" {
		err = fmt.Errorf("[getClusterConnection] CephStorageClass %q: the CephClusterConnection %q has an empty spec.clusterID field", cephSC.Name, clusterConnectionName)
		return nil, "", err
	}

	return clusterConnection, clusterID, nil
}

// VolumeSnapshotClass

// volumeSnapshotClassEngineOptions identifies ownership of the
// VolumeSnapshotClass each CephStorageClass owns. CephStorageClassManagedLabelValue
// is the managed-by value releases before this migration wrote on it.
func volumeSnapshotClassEngineOptions() snapshotclass.Options {
	return snapshotclass.Options{
		ManagedBy:       StorageClassManagedByValue,
		LegacyManagedBy: []string{CephStorageClassManagedLabelValue},
	}
}

// ConfigureVSClass renders the VolumeSnapshotClass of one CephStorageClass.
func ConfigureVSClass(cephSC *storagev1alpha1.CephStorageClass, clusterID, controllerNamespace string) *unstructured.Unstructured {
	provisioner := GetStorageClassProvisioner(cephSC.Spec.Type)
	params := GetVSClassParams(cephSC, clusterID, controllerNamespace)

	spec := snapshotclass.Spec{
		Driver:         provisioner,
		DeletionPolicy: cephSC.Spec.ReclaimPolicy,
		Parameters:     params,
	}
	return snapshotclass.Build(cephSC.Name, spec, volumeSnapshotClassEngineOptions())
}

// reconcileVolumeSnapshotClass brings the VolumeSnapshotClass of cephSC in line
// with the spec, creating it when it is missing.
//
// On a cluster where the snapshot CRDs are not registered the whole step is
// skipped: snapshots are an optional capability, shipped by another module, and
// a CephStorageClass must not stay unready just because nothing in the cluster
// can take snapshots yet.
func reconcileVolumeSnapshotClass(ctx context.Context, cl client.Client, cephSC *storagev1alpha1.CephStorageClass, clusterID, controllerNamespace string) (bool, string, error) {
	desired := ConfigureVSClass(cephSC, clusterID, controllerNamespace)
	outcome, err := snapshotclass.Reconcile(ctx, cl, desired, volumeSnapshotClassEngineOptions())
	if err == nil && outcome == snapshotclass.CRDAbsent {
		return false, "Successfully reconciled", nil
	}
	var foreign *snapshotclass.ForeignError
	if errors.As(err, &foreign) {
		// A conflicting snapshot class of the same name does not make the
		// StorageClass itself unusable.
		return false, err.Error(), nil
	}
	return engineResult("VolumeSnapshotClass", cephSC.Name, outcome, err)
}

// reconcileVolumeSnapshotClassDeleteFunc removes the VolumeSnapshotClass of a
// CephStorageClass that is being deleted.
//
// A VolumeSnapshotClass created before this migration still carries the
// controller's own finalizer, which the shared engine's Delete does not know
// about: it would otherwise hold the object in Terminating forever. Releasing
// it first, before the engine's own delete/verify sequence, keeps that upgrade
// from hanging.
func reconcileVolumeSnapshotClassDeleteFunc(ctx context.Context, cl client.Client, reader client.Reader, cephSC *storagev1alpha1.CephStorageClass) (bool, string, error) {
	if err := releaseLegacyVolumeSnapshotClassFinalizer(ctx, cl, cephSC.Name); err != nil {
		err = fmt.Errorf("[reconcileVolumeSnapshotClassDeleteFunc] unable to release the legacy finalizer from the VolumeSnapshotClass %s: %w", cephSC.Name, err)
		return true, err.Error(), err
	}

	outcome, err := snapshotclass.Delete(ctx, cl, reader, cephSC.Name, volumeSnapshotClassEngineOptions())
	if err == nil && outcome == snapshotclass.CRDAbsent {
		return false, "", nil
	}
	return engineResult("VolumeSnapshotClass", cephSC.Name, outcome, err)
}

// releaseLegacyVolumeSnapshotClassFinalizer removes the finalizer a release
// before this migration left on the VolumeSnapshotClass of name. The shared
// snapshotclass engine never installs a finalizer of its own, so an object
// created by an older release is otherwise stuck in Terminating once the
// engine issues its delete request. A missing CRD or object is not an error:
// there is nothing to release.
func releaseLegacyVolumeSnapshotClassFinalizer(ctx context.Context, cl client.Client, name string) error {
	vsClass := &unstructured.Unstructured{}
	vsClass.SetGroupVersionKind(volumeSnapshotClassGVK)
	err := cl.Get(ctx, client.ObjectKey{Name: name}, vsClass)
	switch {
	case err == nil:
		return removeFinalizerIfExists(ctx, cl, vsClass, CephStorageClassControllerFinalizerName)
	case k8serr.IsNotFound(err), meta.IsNoMatchError(err):
		return nil
	default:
		return err
	}
}

func GetVSClassParams(cephSC *storagev1alpha1.CephStorageClass, clusterID, controllerNamespace string) map[string]string {
	secretName := internal.CephClusterConnectionSecretPrefix + cephSC.Spec.ConnectionName()

	params := map[string]string{
		"clusterID":                               clusterID,
		internal.CSISnapshotterSecretNameKey:      secretName,
		internal.CSISnapshotterSecretNamespaceKey: controllerNamespace,
	}

	if cephSC.Spec.Type == storagev1alpha1.CephStorageClassTypeRBD {
		params["imageFeatures"] = defaultImageFeatures
	}

	return params
}
