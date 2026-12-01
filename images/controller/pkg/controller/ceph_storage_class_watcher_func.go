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
	"slices"
	"strconv"
	"strings"

	"github.com/google/go-cmp/cmp"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/storage/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	storagev1alpha1 "github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/config"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/internal"
	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/fsreserve"
	"github.com/deckhouse/sds-common-lib/logger"
)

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

func IdentifyReconcileFuncForStorageClass(log logger.Logger, scList *v1.StorageClassList, cephSC *storagev1alpha1.CephStorageClass, controllerNamespace, clusterID string, ignoredLabelPrefixes []string) (reconcileType string, err error) {
	if shouldReconcileStorageClassByCreateFunc(scList, cephSC) {
		return internal.CreateReconcile, nil
	}

	should, err := shouldReconcileStorageClassByUpdateFunc(log, scList, cephSC, controllerNamespace, clusterID, ignoredLabelPrefixes)
	if err != nil {
		return "", err
	}
	if should {
		return internal.UpdateReconcile, nil
	}

	return "", nil
}

// shouldEnqueueCephStorageClassUpdate reports whether an update of a
// CephStorageClass can change the StorageClass built from it, and so has to
// reach the reconciler.
//
// The annotations belong in this list. The share of the filesystem a class asks
// to keep for the superuser is read from them (fsreserve.AnnotationKey) and
// lands in the StorageClass parameters, so putting that annotation on a class
// that already exists - or taking it off - is a change like any other. While
// only the spec and the labels were compared here, such an edit was dropped
// before it ever reached the reconciler, and the value made it into the
// parameters only if something else happened to touch the spec or the labels
// afterwards.
//
// Comparing the whole annotation map rather than the one key costs an
// occasional reconcile that finds nothing to do - the reconciler rebuilds the
// StorageClass and acts only on a real diff - and keeps the next parameter read
// from an annotation from having to remember this place.
func shouldEnqueueCephStorageClassUpdate(oldCephSC, newCephSC *storagev1alpha1.CephStorageClass) bool {
	if newCephSC.DeletionTimestamp != nil {
		return true
	}

	return oldCephSC.Generation != newCephSC.Generation ||
		!cmp.Equal(oldCephSC.Spec, newCephSC.Spec) ||
		!cmp.Equal(oldCephSC.Labels, newCephSC.Labels) ||
		!cmp.Equal(oldCephSC.Annotations, newCephSC.Annotations)
}

func shouldReconcileStorageClassByCreateFunc(scList *v1.StorageClassList, cephSC *storagev1alpha1.CephStorageClass) bool {
	if cephSC.DeletionTimestamp != nil {
		return false
	}

	for _, sc := range scList.Items {
		if sc.Name == cephSC.Name {
			return false
		}
	}

	return true
}

func shouldReconcileStorageClassByUpdateFunc(log logger.Logger, scList *v1.StorageClassList, cephSC *storagev1alpha1.CephStorageClass, controllerNamespace, clusterID string, ignoredLabelPrefixes []string) (bool, error) {
	log = log.Named("storageclass").Named("update")

	if cephSC.DeletionTimestamp != nil {
		return false, nil
	}

	for _, oldSC := range scList.Items {
		if oldSC.Name == cephSC.Name {
			if slices.Contains(allowedProvisioners, oldSC.Provisioner) {
				newSC, err := updateStorageClass(cephSC, &oldSC, controllerNamespace, clusterID, ignoredLabelPrefixes)
				if err != nil {
					return false, err
				}

				diff, err := GetSCDiff(&oldSC, newSC)
				if err != nil {
					return false, err
				}

				if diff != "" {
					log.Debug(fmt.Sprintf("a storage class %s should be updated. Diff: %s", oldSC.Name, diff))
					return true, nil
				}

				// Retry a CephStorageClass whose last reconcile is known to
				// have failed, even when the StorageClass itself needs no
				// change: the failure may have been in the secret this pass
				// reads to build the StorageClass parameters.
				if shouldRetryFailedStorageClass(cephSC.Status) {
					return true, nil
				}

				return false, nil
			}
			err := fmt.Errorf("a storage class %s with provisioner % s does not belong to allowed provisioners: %v", oldSC.Name, oldSC.Provisioner, allowedProvisioners)
			return false, err
		}
	}

	err := fmt.Errorf("a storage class %s does not exist", cephSC.Name)
	return false, err
}

func reconcileStorageClassCreateFunc(
	ctx context.Context,
	cl client.Client,
	log logger.Logger,
	scList *v1.StorageClassList,
	cephSC *storagev1alpha1.CephStorageClass,
	controllerNamespace, clusterID string,
	ignoredLabelPrefixes []string,
) (shouldRequeue bool, msg string, err error) {
	log = log.Named("storageclass").Named("create")

	log.Debug(fmt.Sprintf("starts for CephStorageClass %q", cephSC.Name))

	log.Debug(fmt.Sprintf("starts storage class configuration for the CephStorageClass, name: %s", cephSC.Name))
	newSC, err := ConfigureStorageClass(cephSC, controllerNamespace, clusterID, ignoredLabelPrefixes)
	if err != nil {
		err = fmt.Errorf("[reconcileStorageClassCreateFunc] unable to configure a Storage Class for the CephStorageClass %s: %w", cephSC.Name, err)
		return false, err.Error(), err
	}

	log.Debug(fmt.Sprintf("successfully configurated storage class for the CephStorageClass, name: %s", cephSC.Name))
	log.Trace(fmt.Sprintf("storage class: %+v", newSC))

	created, err := createStorageClassIfNotExists(ctx, cl, scList, newSC)
	if err != nil {
		err = fmt.Errorf("[reconcileStorageClassCreateFunc] unable to create a Storage Class %s: %w", newSC.Name, err)
		return true, err.Error(), err
	}

	log.Debug(fmt.Sprintf("a storage class %s was created: %t", newSC.Name, created))
	if created {
		log.Info(fmt.Sprintf("successfully create storage class, name: %s", newSC.Name))
	} else {
		err = fmt.Errorf("[reconcileStorageClassCreateFunc] Storage class %s already exists", newSC.Name)
		return true, err.Error(), err
	}

	return false, "Successfully created", nil
}

func reconcileStorageClassUpdateFunc(
	ctx context.Context,
	cl client.Client,
	log logger.Logger,
	scList *v1.StorageClassList,
	cephSC *storagev1alpha1.CephStorageClass,
	controllerNamespace, clusterID string,
	ignoredLabelPrefixes []string,
) (shouldRequeue bool, msg string, err error) {
	log = log.Named("storageclass").Named("update")

	log.Debug(fmt.Sprintf("starts for CephStorageClass %q", cephSC.Name))

	var oldSC *v1.StorageClass
	for _, s := range scList.Items {
		if s.Name == cephSC.Name {
			oldSC = &s
			break
		}
	}

	if oldSC == nil {
		err = fmt.Errorf("[reconcileStorageClassUpdateFunc] unable to find a storage class for the CephStorageClass %s: %w", cephSC.Name, err)
		return true, err.Error(), err
	}

	log.Debug(fmt.Sprintf("successfully found a storage class for the CephStorageClass, name: %s", cephSC.Name))
	log.Trace(fmt.Sprintf("storage class: %+v", oldSC))

	newSC, err := updateStorageClass(cephSC, oldSC, controllerNamespace, clusterID, ignoredLabelPrefixes)
	if err != nil {
		err = fmt.Errorf("[reconcileStorageClassUpdateFunc] unable to configure a Storage Class for the CephStorageClass %s: %w", cephSC.Name, err)
		return true, err.Error(), err
	}

	log.Debug(fmt.Sprintf("successfully configurated storage class for the CephStorageClass, name: %s", cephSC.Name))
	log.Trace(fmt.Sprintf("new storage class: %+v", newSC))
	log.Trace(fmt.Sprintf("old storage class: %+v", oldSC))

	specDiff, err := getSCSpecDiff(oldSC, newSC)
	if err != nil {
		err = fmt.Errorf("[reconcileStorageClassUpdateFunc] unable to compare the Storage Class %s: %w", newSC.Name, err)
		return true, err.Error(), err
	}

	if specDiff == "" {
		metadataDiff := getSCMetadataDiff(oldSC, newSC)
		if metadataDiff == "" {
			log.Debug(fmt.Sprintf("a Storage Class %s is up to date", newSC.Name))
			return false, "Successfully updated", nil
		}

		log.Debug(fmt.Sprintf("a Storage Class %s differs only in metadata: %s", newSC.Name, metadataDiff))
		err = updateStorageClassMetadata(ctx, cl, oldSC, newSC)
		if err != nil {
			err = fmt.Errorf("[reconcileStorageClassUpdateFunc] unable to update the metadata of a Storage Class %s: %w", newSC.Name, err)
			return true, err.Error(), err
		}

		log.Info(fmt.Sprintf("the metadata of a Storage Class %s was successfully updated", newSC.Name))
		return false, "Successfully updated", nil
	}

	log.Debug(fmt.Sprintf("a Storage Class %s has to be recreated: %s", newSC.Name, specDiff))
	err = recreateStorageClass(ctx, cl, oldSC, newSC)
	if err != nil {
		err = fmt.Errorf("[reconcileStorageClassUpdateFunc] unable to recreate a Storage Class %s: %w", newSC.Name, err)
		return true, err.Error(), err
	}

	log.Info(fmt.Sprintf("a Storage Class %s was successfully recreated", newSC.Name))

	return false, "Successfully updated", nil
}

func reconcileStorageClassDeleteFunc(
	ctx context.Context,
	cl client.Client,
	log logger.Logger,
	scList *v1.StorageClassList,
	cephSC *storagev1alpha1.CephStorageClass,
) (shouldRequeue bool, msg string, err error) {
	log = log.Named("storageclass").Named("delete")

	log.Debug(fmt.Sprintf("starts for CephStorageClass %q", cephSC.Name))

	var sc *v1.StorageClass
	for _, s := range scList.Items {
		if s.Name == cephSC.Name {
			sc = &s
			break
		}
	}

	if sc == nil {
		log.Info(fmt.Sprintf("no storage class found for the CephStorageClass, name: %s", cephSC.Name))
	}

	if sc != nil {
		log.Info(fmt.Sprintf("successfully found a storage class for the CephStorageClass %s", cephSC.Name))
		log.Debug(fmt.Sprintf("starts identifying a provisioner for the storage class %s", sc.Name))

		if slices.Contains(allowedProvisioners, sc.Provisioner) {
			log.Info(fmt.Sprintf("the storage class %s provisioner %s belongs to allowed provisioners: %v", sc.Name, sc.Provisioner, allowedProvisioners))
			err := deleteStorageClass(ctx, cl, sc)
			if err != nil {
				err = fmt.Errorf("[reconcileStorageClassDeleteFunc] unable to delete a storage class %s: %w", sc.Name, err)
				return true, err.Error(), err
			}
			log.Info(fmt.Sprintf("successfully deleted a storage class, name: %s", sc.Name))
		}

		if !slices.Contains(allowedProvisioners, sc.Provisioner) {
			log.Info(fmt.Sprintf("a storage class %s with provisioner %s does not belong to allowed provisioners: %v. Skip deletion of storage class", sc.Name, sc.Provisioner, allowedProvisioners))
		}
	}

	log.Debug("ends the reconciliation")
	return false, "", nil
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

	sc := &v1.StorageClass{
		TypeMeta: metav1.TypeMeta{
			Kind:       StorageClassKind,
			APIVersion: StorageClassAPIVersion,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      cephSC.Name,
			Namespace: cephSC.Namespace,
			Annotations: map[string]string{
				internal.CephStorageClassVolumeSnapshotClassAnnotationKey: cephSC.Name,
			},
			Finalizers: []string{CephStorageClassControllerFinalizerName},
		},
		Parameters:           params,
		Provisioner:          provisioner,
		ReclaimPolicy:        &reclaimPolicy,
		VolumeBindingMode:    &volumeBindingMode,
		AllowVolumeExpansion: &allowVolumeExpansion,
	}

	if cephSC.Spec.Type == storagev1alpha1.CephStorageClassTypeRBD {
		sc.MountOptions = storagev1alpha1.DefaultMountOptionsRBD
	}

	sc.Labels = filterLabelsForStorageClass(cephSC.Labels, ignoredLabelPrefixes)
	sc.Labels[internal.StorageManagedLabelKey] = StorageClassManagedByValue

	return sc, nil
}

// filterLabelsForStorageClass returns a fresh map containing all labels from src
// whose keys do NOT match any of the prefixes in ignoredPrefixes. The returned map
// is always non-nil so that callers can unconditionally set the managed-by label
// without an additional nil check.
func filterLabelsForStorageClass(src map[string]string, ignoredPrefixes []string) map[string]string {
	out := make(map[string]string, len(src))
	for k, v := range src {
		if isIgnoredLabelKey(k, ignoredPrefixes) {
			continue
		}
		out[k] = v
	}
	return out
}

// isIgnoredLabelKey reports whether key starts with any non-empty prefix from
// ignoredPrefixes. Empty prefixes are skipped explicitly: HasPrefix(_, "") is
// always true and would otherwise drop every label, breaking propagation.
func isIgnoredLabelKey(key string, ignoredPrefixes []string) bool {
	for _, p := range ignoredPrefixes {
		if p == "" {
			continue
		}
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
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
	secretName := internal.CephClusterConnectionSecretPrefix + cephSC.Spec.ClusterConnectionName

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

	cond := conditions.Ready(generation, reconcileErr)
	if cond.Message == "" {
		cond.Message = msg
	}
	var waitErr *waitingForConnectionError
	if errors.As(reconcileErr, &waitErr) {
		cond.Reason = conditions.ReasonWaitingForDependency
	}

	return conditions.UpdateStatus(ctx, cl, cephSC, func(sc *storagev1alpha1.CephStorageClass) {
		if sc.Status == nil {
			sc.Status = &storagev1alpha1.CephStorageClassStatus{}
		}
		sc.Status.ObservedGeneration = generation
		conditions.Set(&sc.Status.Conditions, cond)
		sc.Status.Phase = phaseFromReady(sc.Status.Conditions)
		sc.Status.Reason = cond.Message
	}, conditions.WithEvents(recorder, cephStorageClassConditions))
}

func createStorageClassIfNotExists(ctx context.Context, cl client.Client, scList *v1.StorageClassList, sc *v1.StorageClass) (bool, error) {
	for _, s := range scList.Items {
		if s.Name == sc.Name {
			return false, nil
		}
	}

	err := cl.Create(ctx, sc)
	if err != nil {
		return false, err
	}

	return true, err
}

// GetSCDiff describes the first difference between the StorageClass in the
// cluster and the one built from the CephStorageClass, or returns "" when there
// is none.
func GetSCDiff(oldSC, newSC *v1.StorageClass) (string, error) {
	diff, err := getSCSpecDiff(oldSC, newSC)
	if err != nil || diff != "" {
		return diff, err
	}

	return getSCMetadataDiff(oldSC, newSC), nil
}

// getSCSpecDiff compares the fields outside the metadata. A difference there is
// applied by recreating the StorageClass: the API server refuses to change
// parameters, provisioner, reclaimPolicy and volumeBindingMode of an existing
// one.
func getSCSpecDiff(oldSC, newSC *v1.StorageClass) (string, error) {
	if oldSC.Provisioner != newSC.Provisioner {
		err := fmt.Errorf("CephStorageClass %q: the provisioner field is different in the StorageClass %q", newSC.Name, oldSC.Name)
		return "", err
	}

	if *oldSC.ReclaimPolicy != *newSC.ReclaimPolicy {
		diff := fmt.Sprintf("ReclaimPolicy: %q -> %q", *oldSC.ReclaimPolicy, *newSC.ReclaimPolicy)
		return diff, nil
	}

	if *oldSC.VolumeBindingMode != *newSC.VolumeBindingMode {
		diff := fmt.Sprintf("VolumeBindingMode: %q -> %q", *oldSC.VolumeBindingMode, *newSC.VolumeBindingMode)
		return diff, nil
	}

	if *oldSC.AllowVolumeExpansion != *newSC.AllowVolumeExpansion {
		diff := fmt.Sprintf("AllowVolumeExpansion: %t -> %t", *oldSC.AllowVolumeExpansion, *newSC.AllowVolumeExpansion)
		return diff, nil
	}

	if !cmp.Equal(oldSC.Parameters, newSC.Parameters) {
		diff := fmt.Sprintf("Parameters: %+v -> %+v", oldSC.Parameters, newSC.Parameters)
		return diff, nil
	}

	if !cmp.Equal(oldSC.MountOptions, newSC.MountOptions) {
		diff := fmt.Sprintf("MountOptions: %v -> %v", oldSC.MountOptions, newSC.MountOptions)
		return diff, nil
	}

	return "", nil
}

// getSCMetadataDiff compares the metadata the controller manages, which
// updateStorageClassMetadata applies in place. Finalizers set by others are not
// a difference: only a missing finalizer of this controller is.
func getSCMetadataDiff(oldSC, newSC *v1.StorageClass) string {
	if !cmp.Equal(oldSC.Labels, newSC.Labels) {
		return fmt.Sprintf("Labels: %+v -> %+v", oldSC.Labels, newSC.Labels)
	}

	if !cmp.Equal(oldSC.Annotations, newSC.Annotations) {
		return fmt.Sprintf("Annotations: %+v -> %+v", oldSC.Annotations, newSC.Annotations)
	}

	for _, f := range newSC.Finalizers {
		if !slices.Contains(oldSC.Finalizers, f) {
			return fmt.Sprintf("Finalizers: %+v -> %+v", oldSC.Finalizers, newSC.Finalizers)
		}
	}

	return ""
}

// updateStorageClassMetadata writes the labels, annotations and finalizers of
// newSC to the existing StorageClass, keeping the finalizers others have put on
// it.
func updateStorageClassMetadata(ctx context.Context, cl client.Client, oldSC, newSC *v1.StorageClass) error {
	sc := oldSC.DeepCopy()
	sc.Labels = newSC.Labels
	sc.Annotations = newSC.Annotations
	for _, f := range newSC.Finalizers {
		if !slices.Contains(sc.Finalizers, f) {
			sc.Finalizers = append(sc.Finalizers, f)
		}
	}

	return cl.Update(ctx, sc)
}

func recreateStorageClass(ctx context.Context, cl client.Client, oldSC, newSC *v1.StorageClass) error {
	// It is necessary to pass the original StorageClass to the delete operation because
	// the deletion will not succeed if the fields in the StorageClass provided to delete
	// differ from those currently in the cluster.
	err := deleteStorageClass(ctx, cl, oldSC)
	if err != nil {
		err = fmt.Errorf("[recreateStorageClass] unable to delete a storage class %s: %s", oldSC.Name, err.Error())
		return err
	}

	err = cl.Create(ctx, newSC)
	if err != nil {
		err = fmt.Errorf("[recreateStorageClass] unable to create a storage class %s: %s", newSC.Name, err.Error())
		return err
	}

	return nil
}

func deleteStorageClass(ctx context.Context, cl client.Client, sc *v1.StorageClass) error {
	if !slices.Contains(allowedProvisioners, sc.Provisioner) {
		return fmt.Errorf("a storage class %s with provisioner %s does not belong to allowed provisioners: %v", sc.Name, sc.Provisioner, allowedProvisioners)
	}

	err := removeFinalizerIfExists(ctx, cl, sc, CephStorageClassControllerFinalizerName)
	if err != nil {
		return err
	}

	err = cl.Delete(ctx, sc)
	if err != nil {
		return err
	}

	return nil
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

	if cephSC.Spec.ClusterConnectionName == "" {
		validationPassed = false
		failedMsgBuilder.WriteString("the spec.clusterConnectionName field is empty; ")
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

func getClusterConnection(ctx context.Context, cl client.Client, cephSC *storagev1alpha1.CephStorageClass) (*storagev1alpha1.CephClusterConnection, string, error) {
	clusterConnectionName := cephSC.Spec.ClusterConnectionName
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

func updateStorageClass(cephSC *storagev1alpha1.CephStorageClass, oldSC *v1.StorageClass, controllerNamespace, clusterID string, ignoredLabelPrefixes []string) (*v1.StorageClass, error) {
	newSC, err := ConfigureStorageClass(cephSC, controllerNamespace, clusterID, ignoredLabelPrefixes)
	if err != nil {
		return nil, err
	}

	if oldSC.Annotations != nil {
		newSC.Annotations = oldSC.Annotations
	}

	return newSC, nil
}

// VolumeSnaphotClass
func IdentifyReconcileFuncForVSClass(log logger.Logger, vsClassList *snapshotv1.VolumeSnapshotClassList, cephSC *storagev1alpha1.CephStorageClass, clusterID, controllerNamespace string) (reconcileType string, oldVSClass, newVSClass *snapshotv1.VolumeSnapshotClass) {
	log = log.Named("volumesnapshotclass")

	oldVSClass = findVSClass(vsClassList, cephSC.Name)

	if oldVSClass == nil {
		log.Debug(fmt.Sprintf("no volume snapshot class found for the CephStorageClass %s", cephSC.Name))
	} else {
		log.Debug(fmt.Sprintf("finds old volume snapshot class for the CephStorageClass %s", cephSC.Name))
		log.Trace(fmt.Sprintf("old volume snapshot class: %+v", oldVSClass))
	}

	newVSClass = ConfigureVSClass(oldVSClass, cephSC, clusterID, controllerNamespace)
	log.Debug(fmt.Sprintf("successfully configurated new volume snapshot class for the CephStorageClass %s", cephSC.Name))
	log.Trace(fmt.Sprintf("new volume snapshot class: %+v", newVSClass))

	if shouldReconcileVSClassByCreateFunc(oldVSClass, cephSC) {
		return internal.CreateReconcile, nil, newVSClass
	}

	if shouldReconcileVSClassByUpdateFunc(log, oldVSClass, newVSClass, cephSC) {
		return internal.UpdateReconcile, oldVSClass, newVSClass
	}

	return "", oldVSClass, newVSClass
}

func shouldReconcileVSClassByCreateFunc(oldVSClass *snapshotv1.VolumeSnapshotClass, cephSC *storagev1alpha1.CephStorageClass) bool {
	if cephSC.DeletionTimestamp != nil {
		return false
	}

	if oldVSClass != nil {
		return false
	}

	return true
}

func shouldReconcileVSClassByUpdateFunc(log logger.Logger, oldVSClass, newVSClass *snapshotv1.VolumeSnapshotClass, cephSC *storagev1alpha1.CephStorageClass) bool {
	if cephSC.DeletionTimestamp != nil {
		return false
	}

	if oldVSClass == nil {
		return false
	}

	diff := CompareVSClasses(oldVSClass, newVSClass)
	if diff != "" {
		log.Named("volumesnapshotclass").Named("update").Debug(fmt.Sprintf("a volume snapshot class %s should be updated. Diff: %s", oldVSClass.Name, diff))
		return true
	}

	return false
}

func findVSClass(vsClassList *snapshotv1.VolumeSnapshotClassList, name string) *snapshotv1.VolumeSnapshotClass {
	for _, vsClass := range vsClassList.Items {
		if vsClass.Name == name {
			return &vsClass
		}
	}
	return nil
}

func ConfigureVSClass(oldVSClass *snapshotv1.VolumeSnapshotClass, cephSC *storagev1alpha1.CephStorageClass, clusterID, controllerNamespace string) *snapshotv1.VolumeSnapshotClass {
	deletionPolicy := snapshotv1.DeletionPolicy(cephSC.Spec.ReclaimPolicy)
	provisioner := GetStorageClassProvisioner(cephSC.Spec.Type)
	params := GetVSClassParams(cephSC, clusterID, controllerNamespace)

	newVSClass := &snapshotv1.VolumeSnapshotClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: cephSC.Name,
			Labels: map[string]string{
				CephStorageClassManagedLabelKey: CephStorageClassManagedLabelValue,
			},
			Finalizers: []string{CephStorageClassControllerFinalizerName},
		},
		Driver:         provisioner,
		DeletionPolicy: deletionPolicy,
		Parameters:     params,
	}

	if oldVSClass != nil {
		if oldVSClass.Labels != nil {
			newVSClass.Labels = labels.Merge(oldVSClass.Labels, newVSClass.Labels)
		}
		if oldVSClass.Annotations != nil {
			newVSClass.Annotations = oldVSClass.Annotations
		}
	}

	return newVSClass
}

func CompareVSClasses(vsClass, newVSClass *snapshotv1.VolumeSnapshotClass) string {
	var diffs []string

	if vsClass.DeletionPolicy != newVSClass.DeletionPolicy {
		diffs = append(diffs, fmt.Sprintf("DeletionPolicy: %s -> %s", vsClass.DeletionPolicy, newVSClass.DeletionPolicy))
	}

	if !cmp.Equal(vsClass.Parameters, newVSClass.Parameters) {
		diffs = append(diffs,
			fmt.Sprintf("Parameters diff: %s", cmp.Diff(vsClass.Parameters, newVSClass.Parameters)))
	}

	if !cmp.Equal(vsClass.Labels, newVSClass.Labels) {
		diffs = append(diffs,
			fmt.Sprintf("Labels diff: %s", cmp.Diff(vsClass.Labels, newVSClass.Labels)))
	}

	if !cmp.Equal(vsClass.Annotations, newVSClass.Annotations) {
		diffs = append(diffs,
			fmt.Sprintf("Annotations diff: %s", cmp.Diff(vsClass.Annotations, newVSClass.Annotations)))
	}

	return strings.Join(diffs, ", ")
}

func reconcileVolumeSnapshotClassCreateFunc(
	ctx context.Context,
	cl client.Client,
	log logger.Logger,
	newVSClass *snapshotv1.VolumeSnapshotClass,
) (bool, error) {
	log = log.Named("volumesnapshotclass").Named("create")

	log.Debug(fmt.Sprintf("starts for VolumeSnapshotClass %q", newVSClass.Name))
	log.Trace(fmt.Sprintf("volume snapshot class: %+v", newVSClass))

	err := cl.Create(ctx, newVSClass)
	if err != nil {
		err = fmt.Errorf("[reconcileVolumeSnapshotClassCreateFunc] unable to create a VolumeSnapshotClass %s: %w", newVSClass.Name, err)
		return true, err
	}

	log.Info(fmt.Sprintf("successfully create volume snapshot class, name: %s", newVSClass.Name))

	return false, nil
}

func reconcileVolumeSnapshotClassUpdateFunc(
	ctx context.Context,
	cl client.Client,
	log logger.Logger,
	oldVSClass *snapshotv1.VolumeSnapshotClass,
	newVSClass *snapshotv1.VolumeSnapshotClass,
) (bool, error) {
	log = log.Named("volumesnapshotclass").Named("update")

	log.Debug(fmt.Sprintf("starts for VolumeSnapshotClass %q", newVSClass.Name))

	newVSClass.ResourceVersion = oldVSClass.ResourceVersion
	err := cl.Update(ctx, newVSClass)
	if err != nil {
		err = fmt.Errorf("[reconcileVolumeSnapshotClassUpdateFunc] unable to update a VolumeSnapshotClass %s: %w", newVSClass.Name, err)
		return true, err
	}

	log.Info(fmt.Sprintf("successfully updated a VolumeSnapshotClass, name: %s", newVSClass.Name))

	return false, nil
}

func reconcileVolumeSnapshotClassDeleteFunc(
	ctx context.Context,
	cl client.Client,
	log logger.Logger,
	oldVSClass *snapshotv1.VolumeSnapshotClass,
	cephSC *storagev1alpha1.CephStorageClass,
) (bool, error) {
	log = log.Named("volumesnapshotclass").Named("delete")

	log.Debug(fmt.Sprintf("starts for VolumeSnapshotClass %q", cephSC.Name))

	if oldVSClass == nil {
		log.Info(fmt.Sprintf("no volume snapshot class found for the CephStorageClass, name: %s", cephSC.Name))
		log.Debug("ends the reconciliation")
		return false, nil
	}

	log.Info(fmt.Sprintf("successfully found a volume snapshot class %s for the CephStorageClass %s", oldVSClass.Name, cephSC.Name))
	log.Trace(fmt.Sprintf("volume snapshot class: %+v", oldVSClass))

	if !slices.Contains(allowedProvisioners, oldVSClass.Driver) {
		log.Info(fmt.Sprintf("the volume snapshot class %s driver %s does not belong to allowed provisioners: %v. Skip deletion", oldVSClass.Name, oldVSClass.Driver, allowedProvisioners))
		return false, nil
	}

	err := deleteVolumeSnapshotClass(ctx, cl, oldVSClass)
	if err != nil {
		err = fmt.Errorf("[reconcileVolumeSnapshotClassDeleteFunc] unable to delete a volume snapshot class %s: %w", oldVSClass.Name, err)
		return true, err
	}

	log.Info(fmt.Sprintf("successfully deleted a volume snapshot class, name: %s", oldVSClass.Name))

	log.Debug("ends the reconciliation")
	return false, nil
}

func deleteVolumeSnapshotClass(ctx context.Context, cl client.Client, vsClass *snapshotv1.VolumeSnapshotClass) error {
	if !slices.Contains(allowedProvisioners, vsClass.Driver) {
		return fmt.Errorf("a volume snapshot class %s with driver %s does not belong to allowed provisioners: %v", vsClass.Name, vsClass.Driver, allowedProvisioners)
	}

	err := removeFinalizerIfExists(ctx, cl, vsClass, CephStorageClassControllerFinalizerName)
	if err != nil {
		return err
	}

	err = cl.Delete(ctx, vsClass)
	if err != nil {
		return err
	}

	return nil
}

func GetVSClassParams(cephSC *storagev1alpha1.CephStorageClass, clusterID, controllerNamespace string) map[string]string {
	secretName := internal.CephClusterConnectionSecretPrefix + cephSC.Spec.ClusterConnectionName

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
