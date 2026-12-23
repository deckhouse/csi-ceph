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

package hooks_common

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/deckhouse/module-sdk/pkg"
	"github.com/deckhouse/module-sdk/pkg/registry"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/csi-ceph/api/v1alpha1"
	oldApi "github.com/deckhouse/csi-ceph/hooks/go/api/v1alpha1"
	funcs "github.com/deckhouse/csi-ceph/hooks/go/funcs"
)

const (
	// CephClusterAuthenticationMigratedLabel      = "storage.deckhouse.io/migratedFromCephClusterAuthentication"
	// CephClusterAuthenticationMigratedLabelValue = "true"
	CephCSIMigratedLabel          = "storage.deckhouse.io/migratedFromCephCSI"
	CephCSIMigratedLabelValueTrue = "true"

	CephCSIMigrateBackupSource = "migrate-from-ceph-csi-module"

	CephCSISecretPrefix = "csi-"
	CSICephSecretPrefix = "csi-ceph-secret-for-"

	MountOptionsLabelKey         = "storage.deckhouse.io/mount-options"
	AllowVolumeExpansionLabelKey = "storage.deckhouse.io/allow-volume-expansion"
	CephFSPoolLabelKey           = "storage.deckhouse.io/cephfs-pool"

	LogPrefix          = "migrate-from-ceph-csi-module"
	DiscardMountOption = "discard"

	CephFSDefaultPool                = "cephfs_data"
	prometheusOperatorNamespace      = "d8-operator-prometheus"
	prometheusOperatorDeploymentName = "prometheus-operator"
)

var (
	BackupTime = time.Now()
)

var _ = registry.RegisterFunc(configMigrateAuthToConnection, handlerMigrateFromCephCsiModule)

var configMigrateAuthToConnection = &pkg.HookConfig{
	OnBeforeHelm: &pkg.OrderedConfig{Order: 5},
}

func handlerMigrateFromCephCsiModule(ctx context.Context, _ *pkg.HookInput) error {
	cl, err := funcs.NewKubeClient()
	if err != nil {
		fmt.Printf("%s", err.Error())
		return err
	}

	return migrateFromCephCSIModule(ctx, cl)
}

func migrateFromCephCSIModule(ctx context.Context, cl client.Client) error {
	unrecorded := leftAtZero(ctx, cl)
	err := migrateDriversAndSnapshots(ctx, cl, unrecorded)
	if err == nil {
		err = retainUnclaimedPVs(ctx, cl)
	}

	// Runs every time: an earlier run may have stopped before it got here. A
	// failure is only a warning. An error would keep Helm, and with it the CSI
	// components of all workloads, waiting for a Deployment of another module,
	// for good when its update is refused. The record stays on the Deployment, and
	// the scheduled hook goes on trying.
	if resumeErr := resumePrometheusOperator(ctx, cl, unrecorded); resumeErr != nil {
		fmt.Printf("[%s]: WARNING: %s; it will be retried, or run: %s\n", LogPrefix, resumeErr, funcs.ScaleUpCommand(prometheusOperatorNamespace, prometheusOperatorDeploymentName))
	}
	return err
}

// retainUnclaimedPVs returns an error when it could not check a PV: the hook is
// run again then, and the provisioner stays away from the volumes until it can.
func retainUnclaimedPVs(ctx context.Context, cl client.Client) error {
	running, err := runningDrivers(ctx, cl)
	if err != nil {
		return err
	}
	if err := funcs.RetainUnclaimedPVs(ctx, cl, CephCSIMigrateBackupSource, running, LogPrefix); err != nil {
		fmt.Printf("[%s]: RetainUnclaimedPVs error %s\n", LogPrefix, err.Error())
		return err
	}
	return nil
}

// runningDrivers returns the CSI drivers whose controller is in the cluster, as in
// every run after the migration. The migration deletes the controllers, and Helm
// brings them back only after the hook has succeeded.
func runningDrivers(ctx context.Context, cl client.Client) ([]string, error) {
	var running []string
	for name, driver := range map[string]string{"csi-controller-rbd": "rbd.csi.ceph.com", "csi-controller-cephfs": "cephfs.csi.ceph.com"} {
		deployment := &appsv1.Deployment{}
		err := cl.Get(ctx, client.ObjectKey{Namespace: funcs.ModuleNamespace, Name: name}, deployment)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("get Deployment %s: %w", name, err)
		}
		if deployment.DeletionTimestamp == nil && (deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 0) {
			running = append(running, driver)
		}
	}
	return running, nil
}

func migrateDriversAndSnapshots(ctx context.Context, cl client.Client, unrecorded bool) error {
	fmt.Printf("[%s]: Started migration from Ceph CSI module\n", LogPrefix)

	cephCSIDriverListToMigrate, err := driversToMigrate(ctx, cl)
	if err != nil {
		fmt.Printf("[%s]: CephCSIDriverList get error %s\n", LogPrefix, err.Error())
		return err
	}

	pvList := &v1.PersistentVolumeList{}
	var restoredPVs []funcs.PVRestore
	cephClusterConnectionList := &v1alpha1.CephClusterConnectionList{}
	cephStorageClassList := &v1alpha1.CephStorageClassList{}

	if len(cephCSIDriverListToMigrate.Items) != 0 {
		pvRestores, err := funcs.PendingPVRestores(ctx, cl, CephCSIMigrateBackupSource, LogPrefix)
		if err != nil {
			fmt.Printf("[%s]: PendingPVRestores error %s\n", LogPrefix, err.Error())
			return err
		}

		fmt.Printf("[%s]: Found %d CephCSIDrivers to migrate. Starting migration for them\n", LogPrefix, len(cephCSIDriverListToMigrate.Items))

		// Only a successful run of the hook lets Helm bring the CSI components
		// back, so find out what can fail before they are removed.
		err = cl.List(ctx, cephClusterConnectionList)
		if err != nil {
			fmt.Printf("[%s]: CephClusterConnectionList get error %s\n", LogPrefix, err.Error())
			return err
		}

		err = cl.List(ctx, cephStorageClassList)
		if err != nil {
			fmt.Printf("[%s]: CephStorageClassList get error %s\n", LogPrefix, err.Error())
			return err
		}

		for i := range cephCSIDriverListToMigrate.Items {
			err = validateResources(ctx, cl, &cephCSIDriverListToMigrate.Items[i], cephClusterConnectionList, cephStorageClassList)
			if err != nil {
				fmt.Printf("[%s]: CephCSIDriver %s cannot be migrated: %s\n", LogPrefix, cephCSIDriverListToMigrate.Items[i].Name, err.Error())
				return err
			}
		}

		fmt.Printf("[%s]: Disabling csi controllers and csi node for cephfs and rbd in namespace %s\n", LogPrefix, funcs.ModuleNamespace)
		err = funcs.DisableCSIComponents(ctx, cl, LogPrefix)
		if err != nil {
			fmt.Printf("[%s]: DisableCSIComponents error %s\n", LogPrefix, err.Error())
			return err
		}

		restoredPVs, err = funcs.RestorePVs(ctx, cl, pvRestores, LogPrefix)
		if err != nil {
			fmt.Printf("[%s]: RestorePVs error %s\n", LogPrefix, err.Error())
			return err
		}
		err = cl.List(ctx, pvList)
		if err != nil {
			fmt.Printf("[%s]: PVList get error %s\n", LogPrefix, err.Error())
			return err
		}
	} else {
		fmt.Printf("[%s]: No CephCSIDrivers found\n", LogPrefix)

		pendingBackups, err := funcs.PendingPVBackupNames(ctx, cl, CephCSIMigrateBackupSource)
		switch {
		case err != nil:
			fmt.Printf("[%s]: WARNING: cannot list backups of PersistentVolumes the migration did not recreate: %s\n", LogPrefix, err.Error())
		case len(pendingBackups) != 0:
			fmt.Printf("[%s]: WARNING: no CephCSIDriver is being migrated, so the PersistentVolumes in %d CephMetadataBackups are not recreated: %s. Recreate them manually from the backups if they are missing\n", LogPrefix, len(pendingBackups), strings.Join(pendingBackups, ", "))
		}
	}

	if len(cephCSIDriverListToMigrate.Items) != 0 {
		err := funcs.PauseDeployment(ctx, cl, prometheusOperatorNamespace, prometheusOperatorDeploymentName, unrecorded, LogPrefix)
		if err != nil {
			fmt.Printf("[%s]: WARNING: %s\n", LogPrefix, err.Error())
		}
	}

	for _, cephCSIDriver := range cephCSIDriverListToMigrate.Items {
		if cephCSIDriver.Labels[CephCSIMigratedLabel] == CephCSIMigratedLabelValueTrue {
			continue
		}

		fmt.Printf("[%s]: Processing CephCSIDriver %s\n", LogPrefix, cephCSIDriver.Name)

		cephClusterConnectionName := cephCSIDriver.Name
		newSecretName := CSICephSecretPrefix + cephClusterConnectionName
		fmt.Printf("[%s]: New secret name %s\n", LogPrefix, newSecretName)

		if funcs.GetClusterConnectionByName(cephClusterConnectionList, cephClusterConnectionName, LogPrefix) == nil {
			fmt.Printf("[%s]: Creating new CephClusterConnection\n", LogPrefix)
			err := cl.Create(ctx, newCephClusterConnection(&cephCSIDriver))
			if err != nil {
				err = withoutMessage(err)
				fmt.Printf("[%s]: cephClusterConnection create error %s\n", LogPrefix, err.Error())
				return err
			}
		}

		for _, cephStorageClass := range newCephStorageClasses(&cephCSIDriver) {
			fmt.Printf("[%s]: Processing %s StorageClass %s\n", LogPrefix, cephStorageClass.Spec.Type, cephStorageClass.Name)

			if funcs.GetCephStorageClassByName(cephStorageClassList, cephStorageClass.Name, LogPrefix) == nil {
				fmt.Printf("[%s]: Creating new CephStorageClass\n", LogPrefix)
				err := cl.Create(ctx, cephStorageClass.DeepCopy())
				if err != nil {
					fmt.Printf("[%s]: CephStorageClass create error %s\n", LogPrefix, err.Error())
					return err
				}
			}

			err := funcs.MigratePVsToNewSecret(ctx, cl, pvList, BackupTime, cephStorageClass.Name, newSecretName, CephCSIMigrateBackupSource, LogPrefix)
			if err != nil {
				fmt.Printf("[%s]: MigratePVsToNewSecret error %s\n", LogPrefix, err.Error())
				return err
			}
		}
	}

	// The drivers come last: only an unmarked one makes the next run restore PVs.
	err = funcs.CompleteRestoredPVs(ctx, cl, pvList, restoredPVs, LogPrefix)
	if err != nil {
		fmt.Printf("[%s]: CompleteRestoredPVs error %s\n", LogPrefix, err.Error())
		return err
	}

	for _, cephCSIDriver := range cephCSIDriverListToMigrate.Items {
		if cephCSIDriver.Labels == nil {
			cephCSIDriver.Labels = make(map[string]string)
		}
		cephCSIDriver.Labels[CephCSIMigratedLabel] = CephCSIMigratedLabelValueTrue
		err = cl.Update(ctx, &cephCSIDriver)
		if err != nil {
			err = withoutMessage(err)
			fmt.Printf("[%s]: CephCSIDriver update error %s\n", LogPrefix, err.Error())
			return err
		}
	}

	fmt.Printf("[%s]: Finished migration for CephCSIDrivers\n", LogPrefix)

	fmt.Printf("[%s]: Started migration for VolumeSnapshotClasses and VolumeSnapshotcontents\n", LogPrefix)
	err = funcs.MigrateVSClassesAndVSContentsToNewSecret(ctx, cl, CephCSIMigratedLabel, CephCSISecretPrefix, CSICephSecretPrefix, LogPrefix)
	if err != nil {
		fmt.Printf("[%s]: MigrateVSClassesAndVSContentsToNewSecret error %s\n", LogPrefix, err.Error())
		return err
	}
	fmt.Printf("[%s]: Finished migration for VolumeSnapshotClasses and VolumeSnapshotcontents\n", LogPrefix)

	fmt.Printf("[%s]: Finished migration from Ceph CSI module\n", LogPrefix)

	return nil
}

// driversToMigrate returns an empty list when the cluster has no such kind.
func driversToMigrate(ctx context.Context, cl client.Reader) (*oldApi.CephCSIDriverList, error) {
	drivers := &oldApi.CephCSIDriverList{}
	req, err := labels.NewRequirement(CephCSIMigratedLabel, selection.NotEquals, []string{CephCSIMigratedLabelValueTrue})
	if err != nil {
		return nil, fmt.Errorf("failed to create label requirement: %w", err)
	}
	err = cl.List(ctx, drivers, &client.ListOptions{LabelSelector: labels.NewSelector().Add(*req)})
	if meta.IsNoMatchError(err) {
		return drivers, nil
	}
	return drivers, err
}

// validateResources asks the API server whether it would accept the resources
// the migration creates for the driver.
func validateResources(ctx context.Context, cl client.Client, driver *oldApi.CephCSIDriver, connections *v1alpha1.CephClusterConnectionList, classes *v1alpha1.CephStorageClassList) error {
	if funcs.GetClusterConnectionByName(connections, driver.Name, LogPrefix) == nil {
		if err := cl.Create(ctx, newCephClusterConnection(driver), client.DryRunAll); err != nil {
			return fmt.Errorf("validate CephClusterConnection %s: %w", driver.Name, withoutMessage(err))
		}
	}
	for _, class := range newCephStorageClasses(driver) {
		if funcs.GetCephStorageClassByName(classes, class.Name, LogPrefix) != nil {
			continue
		}
		if err := cl.Create(ctx, class, client.DryRunAll); err != nil {
			return fmt.Errorf("validate CephStorageClass %s: %w", class.Name, err)
		}
	}
	return nil
}

var knownReasons = []metav1.StatusReason{
	metav1.StatusReasonUnauthorized, metav1.StatusReasonForbidden, metav1.StatusReasonNotFound, metav1.StatusReasonAlreadyExists,
	metav1.StatusReasonConflict, metav1.StatusReasonGone, metav1.StatusReasonInvalid, metav1.StatusReasonServerTimeout,
	metav1.StatusReasonTimeout, metav1.StatusReasonTooManyRequests, metav1.StatusReasonBadRequest, metav1.StatusReasonMethodNotAllowed,
	metav1.StatusReasonNotAcceptable, metav1.StatusReasonRequestEntityTooLarge, metav1.StatusReasonUnsupportedMediaType,
	metav1.StatusReasonInternalError, metav1.StatusReasonExpired, metav1.StatusReasonServiceUnavailable,
}

// withoutMessage keeps only the reason of an error of a request that carries the
// user key. The message may quote the key in any form, trimmed or escaped, so it
// is not searched for the key. A webhook chooses the reason as well, so only the
// ones of Kubernetes are kept.
func withoutMessage(err error) error {
	if err == nil {
		return nil
	}
	reason := apierrors.ReasonForError(err)
	if !slices.Contains(knownReasons, reason) {
		reason = "Unknown"
	}
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status: metav1.StatusFailure, Reason: reason,
		Message: fmt.Sprintf("the request failed with the reason %s, the message is left out because the request carries the user key", reason),
	}}
}

func newCephClusterConnection(driver *oldApi.CephCSIDriver) *v1alpha1.CephClusterConnection {
	connection := &v1alpha1.CephClusterConnection{}
	connection.Name = driver.Name
	connection.Labels = map[string]string{CephCSIMigratedLabel: CephCSIMigratedLabelValueTrue}
	connection.Spec = v1alpha1.CephClusterConnectionSpec{
		Monitors:  driver.Spec.Monitors,
		ClusterID: driver.Spec.ClusterID,
		UserID:    driver.Spec.UserID,
		UserKey:   driver.Spec.UserKey,
	}
	if driver.Spec.CephFS != nil && driver.Spec.CephFS.SubvolumeGroup != "" {
		connection.Spec.CephFS = &v1alpha1.CephClusterConnectionSpecCephFS{SubvolumeGroup: driver.Spec.CephFS.SubvolumeGroup}
	}
	return connection
}

func newCephStorageClasses(driver *oldApi.CephCSIDriver) []*v1alpha1.CephStorageClass {
	var classes []*v1alpha1.CephStorageClass
	newClass := func(postfix, reclaimPolicy string, allowVolumeExpansion *bool) *v1alpha1.CephStorageClass {
		class := &v1alpha1.CephStorageClass{}
		class.Name = fmt.Sprintf("%s-%s", driver.Name, postfix)
		class.Labels = map[string]string{CephCSIMigratedLabel: CephCSIMigratedLabelValueTrue}
		class.Spec.ClusterConnectionName = driver.Name
		class.Spec.ReclaimPolicy = reclaimPolicy
		if allowVolumeExpansion != nil && !*allowVolumeExpansion {
			class.Labels[AllowVolumeExpansionLabelKey] = "false"
		}
		classes = append(classes, class)
		return class
	}

	if driver.Spec.CephFS != nil {
		for _, old := range driver.Spec.CephFS.StorageClasses {
			class := newClass(old.NamePostfix, old.ReclaimPolicy, old.AllowVolumeExpansion)
			class.Spec.Type = v1alpha1.CephStorageClassTypeCephFS
			class.Spec.CephFS = &v1alpha1.CephStorageClassCephFS{FSName: old.FsName}
			if old.Pool != "" {
				if old.Pool != CephFSDefaultPool {
					fmt.Printf("[%s]: Pool is not empty and is not equal to the default pool (%s). Please contact tech support for migration assistance if needed.\n", LogPrefix, CephFSDefaultPool)
				}
				class.Labels[CephFSPoolLabelKey] = old.Pool
			}
			if len(old.MountOptions) > 0 {
				class.Labels[MountOptionsLabelKey] = strings.Join(old.MountOptions, ",")
			}
		}
	}

	if driver.Spec.RBD != nil {
		for _, old := range driver.Spec.RBD.StorageClasses {
			class := newClass(old.NamePostfix, old.ReclaimPolicy, old.AllowVolumeExpansion)
			class.Spec.Type = v1alpha1.CephStorageClassTypeRBD
			class.Spec.RBD = &v1alpha1.CephStorageClassRBD{Pool: old.Pool, DefaultFSType: old.DefaultFSType}
			onlyDiscard := len(old.MountOptions) == 1 && old.MountOptions[0] == DiscardMountOption
			if len(old.MountOptions) > 0 && !onlyDiscard {
				class.Labels[MountOptionsLabelKey] = strings.Join(old.MountOptions, ",")
			}
		}
	}
	return classes
}
