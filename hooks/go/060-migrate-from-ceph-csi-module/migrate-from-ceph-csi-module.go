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
	"errors"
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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/csi-ceph/api/v1alpha2"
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

	if len(cephCSIDriverListToMigrate.Items) != 0 {
		pvRestores, err := funcs.PendingPVRestores(ctx, cl, CephCSIMigrateBackupSource, LogPrefix)
		if err != nil {
			fmt.Printf("[%s]: PendingPVRestores error %s\n", LogPrefix, err.Error())
			return err
		}

		fmt.Printf("[%s]: Found %d CephCSIDrivers to migrate. Starting migration for them\n", LogPrefix, len(cephCSIDriverListToMigrate.Items))

		// Only a successful run of the hook lets Helm bring the CSI components
		// back, so find out what can fail before they are removed: the reads that
		// may need the conversion webhook and resources the API server refuses.
		existing, err := existingCephResources(ctx, cl, cephCSIDriverListToMigrate.Items)
		if err != nil {
			fmt.Printf("[%s]: Nothing is migrated: %s\n", LogPrefix, err.Error())
			return err
		}
		err = cl.List(ctx, pvList)
		if err != nil {
			fmt.Printf("[%s]: PVList get error %s\n", LogPrefix, err.Error())
			return err
		}
		for i := range cephCSIDriverListToMigrate.Items {
			err = validateResources(ctx, cl, &cephCSIDriverListToMigrate.Items[i], existing, classesInUse(pvList, pvRestores))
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
		pvList = &v1.PersistentVolumeList{}
		err = cl.List(ctx, pvList)
		if err != nil {
			fmt.Printf("[%s]: PVList get error %s\n", LogPrefix, err.Error())
			return err
		}

		// All resources come before the first PV: one that is not what the
		// migration expects must stop it with every PV intact.
		for i := range cephCSIDriverListToMigrate.Items {
			err = createResources(ctx, cl, &cephCSIDriverListToMigrate.Items[i], existing, classesInUse(pvList, nil))
			if err != nil {
				fmt.Printf("[%s]: CephCSIDriver %s: %s\n", LogPrefix, cephCSIDriverListToMigrate.Items[i].Name, err.Error())
				return err
			}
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

		for _, cephStorageClass := range newCephStorageClasses(&cephCSIDriver) {
			fmt.Printf("[%s]: Processing %s StorageClass %s\n", LogPrefix, cephStorageClass.Spec.Type, cephStorageClass.Name)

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

type cephResource struct{ kind, name string }

func (r cephResource) create(ctx context.Context, cl client.Client, obj client.Object, opts ...client.CreateOption) error {
	err := cl.Create(ctx, obj, opts...)
	if r.kind == funcs.CephClusterConnectionKind {
		return withoutMessage(err)
	}
	return err
}

// existingCephResources reads which of the resources the migration creates for
// the drivers are already in the cluster.
func existingCephResources(ctx context.Context, cl client.Reader, drivers []oldApi.CephCSIDriver) (map[cephResource]*unstructured.Unstructured, error) {
	existing := map[cephResource]*unstructured.Unstructured{}
	for i := range drivers {
		resources := []cephResource{{funcs.CephClusterConnectionKind, drivers[i].Name}}
		for _, class := range newCephStorageClasses(&drivers[i]) {
			resources = append(resources, cephResource{funcs.CephStorageClassKind, class.Name})
		}
		for _, resource := range resources {
			obj, err := funcs.GetCephResource(ctx, cl, resource.kind, resource.name)
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			existing[resource] = obj
		}
	}
	return existing, nil
}

// classesInUse tells which classes have PersistentVolumes the migration still
// has to change for the secret, in the cluster or in the backups.
func classesInUse(pvList *v1.PersistentVolumeList, restores []funcs.PVRestore) func(className, secretName string) bool {
	return func(className, secretName string) bool {
		return funcs.HasPVsToMigrate(pvList, className, secretName) ||
			slices.ContainsFunc(restores, func(restore funcs.PVRestore) bool { return restore.PV.Spec.StorageClassName == className })
	}
}

// validateResources checks the existing resources and asks the API server
// whether it would accept the ones the migration creates for the driver.
func validateResources(ctx context.Context, cl client.Client, driver *oldApi.CephCSIDriver, existing map[cephResource]*unstructured.Unstructured, inUse func(className, secretName string) bool) error {
	return forEachResource(driver, inUse, func(resource cephResource, want client.Object, check func(*unstructured.Unstructured) error) error {
		if obj := existing[resource]; obj != nil {
			return check(obj)
		}
		return client.IgnoreAlreadyExists(resource.create(ctx, cl, want, client.DryRunAll))
	})
}

// createResources creates what existing does not have. An object that has
// appeared since then is checked the same way.
func createResources(ctx context.Context, cl client.Client, driver *oldApi.CephCSIDriver, existing map[cephResource]*unstructured.Unstructured, inUse func(className, secretName string) bool) error {
	return forEachResource(driver, inUse, func(resource cephResource, want client.Object, check func(*unstructured.Unstructured) error) error {
		if existing[resource] != nil {
			return nil
		}
		fmt.Printf("[%s]: Creating new %s %s\n", LogPrefix, resource.kind, resource.name)
		err := resource.create(ctx, cl, want)
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		obj, err := funcs.GetCephResource(ctx, cl, resource.kind, resource.name)
		if err != nil {
			return err
		}
		return check(obj)
	})
}

// forEachResource calls do for the resources of the driver, with a check for an
// object that is already there. Such an object stops the migration only when
// PersistentVolumes would be moved to it and it leads to other data in Ceph:
//   - of a connection these are the cluster and, for CephFS, the subvolume group;
//   - of a class these are the type, the connection, the pool and the file system.
//
// All of them are immutable, so the object is somebody else's and cannot be
// corrected in place. The user, its key and the monitors say how to reach the
// same data and may have been changed by an administrator, for example when the
// key was rotated. A wrong value is corrected in the connection later, and
// nothing is lost until then.
func forEachResource(driver *oldApi.CephCSIDriver, inUse func(className, secretName string) bool, do func(resource cephResource, want client.Object, check func(*unstructured.Unstructured) error) error) error {
	secretName := CSICephSecretPrefix + driver.Name
	classes := newCephStorageClasses(driver)
	checker := func(resource cephResource, used bool, fields map[string]string) func(*unstructured.Unstructured) error {
		return func(obj *unstructured.Unstructured) error {
			err := sameFields(obj, fields)
			if err != nil && !used {
				fmt.Printf("[%s]: WARNING: %s %s: %s; no PersistentVolume is left to migrate for it\n", LogPrefix, resource.kind, resource.name, err)
				return nil
			}
			return err
		}
	}

	connection := newCephClusterConnection(driver)
	resource := cephResource{funcs.CephClusterConnectionKind, connection.Name}
	fields := map[string]string{"clusterID": connection.Spec.ClusterID}
	if driver.Spec.CephFS != nil {
		fields[subvolumeGroupField] = defaultSubvolumeGroup
		if connection.Spec.CephFS != nil {
			fields[subvolumeGroupField] = connection.Spec.CephFS.SubvolumeGroup
		}
	}
	used := slices.ContainsFunc(classes, func(class *v1alpha2.CephStorageClass) bool { return inUse(class.Name, secretName) })
	check := checker(resource, used, fields)
	err := do(resource, connection, func(obj *unstructured.Unstructured) error {
		if err := sameFields(obj, map[string]string{"userID": connection.Spec.UserID, "userKey": connection.Spec.UserKey}); err != nil {
			fmt.Printf("[%s]: WARNING: %s %s is used as it is: %s\n", LogPrefix, resource.kind, resource.name, err)
		}
		return check(obj)
	})
	if err != nil {
		return fmt.Errorf("%s %s: %w", resource.kind, resource.name, err)
	}

	for _, class := range classes {
		resource := cephResource{funcs.CephStorageClassKind, class.Name}
		fields := map[string]string{
			"type": class.Spec.Type, "cephFS.fsName": "", "pool|rbd.pool": class.Spec.Pool,
			"storageConnectionName|clusterConnectionName": class.Spec.StorageConnectionName,
		}
		if class.Spec.CephFS != nil {
			fields["cephFS.fsName"] = class.Spec.CephFS.FSName
		}
		if err := do(resource, class, checker(resource, inUse(class.Name, secretName), fields)); err != nil {
			return fmt.Errorf("%s %s: %w", resource.kind, resource.name, err)
		}
	}
	return nil
}

const (
	subvolumeGroupField = "cephFS.subvolumeGroup"
	// defaultSubvolumeGroup is what ceph-csi uses when the connection has none.
	defaultSubvolumeGroup = "csi"
)

// sameFields compares string fields of the spec and names the ones that differ,
// never their values: one of them is the user key. A field has one path for each
// API version the object can be read in.
func sameFields(obj *unstructured.Unstructured, want map[string]string) error {
	if obj.GetDeletionTimestamp() != nil {
		return errors.New("the existing object is being deleted")
	}
	var different []string
	for paths, value := range want {
		got := ""
		for _, path := range strings.Split(paths, "|") {
			if got == "" {
				got, _, _ = unstructured.NestedString(obj.Object, append([]string{"spec"}, strings.Split(path, ".")...)...)
			}
		}
		if paths == subvolumeGroupField && got == "" {
			got = defaultSubvolumeGroup
		}
		if got != value {
			different = append(different, paths)
		}
	}
	if len(different) != 0 {
		slices.Sort(different)
		return fmt.Errorf("the existing object differs from the CephCSIDriver in %s", strings.Join(different, ", "))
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

func newCephClusterConnection(driver *oldApi.CephCSIDriver) *v1alpha2.CephClusterConnection {
	connection := &v1alpha2.CephClusterConnection{}
	connection.Name = driver.Name
	connection.Labels = map[string]string{CephCSIMigratedLabel: CephCSIMigratedLabelValueTrue}
	connection.Spec = v1alpha2.CephClusterConnectionSpec{
		Monitors:  driver.Spec.Monitors,
		ClusterID: driver.Spec.ClusterID,
		UserID:    driver.Spec.UserID,
		UserKey:   driver.Spec.UserKey,
	}
	if driver.Spec.CephFS != nil && driver.Spec.CephFS.SubvolumeGroup != "" {
		connection.Spec.CephFS = &v1alpha2.CephClusterConnectionSpecCephFS{SubvolumeGroup: driver.Spec.CephFS.SubvolumeGroup}
	}
	return connection
}

func newCephStorageClasses(driver *oldApi.CephCSIDriver) []*v1alpha2.CephStorageClass {
	var classes []*v1alpha2.CephStorageClass
	newClass := func(postfix, reclaimPolicy string, allowVolumeExpansion *bool) *v1alpha2.CephStorageClass {
		class := &v1alpha2.CephStorageClass{}
		class.Name = fmt.Sprintf("%s-%s", driver.Name, postfix)
		class.Labels = map[string]string{CephCSIMigratedLabel: CephCSIMigratedLabelValueTrue}
		class.Spec.StorageConnectionName = driver.Name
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
			class.Spec.Type = v1alpha2.CephStorageClassTypeCephFS
			class.Spec.CephFS = &v1alpha2.CephStorageClassCephFS{FSName: old.FsName}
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
			class.Spec.Type = v1alpha2.CephStorageClassTypeRBD
			class.Spec.Pool, class.Spec.FSType = old.Pool, old.DefaultFSType
			onlyDiscard := len(old.MountOptions) == 1 && old.MountOptions[0] == DiscardMountOption
			if len(old.MountOptions) > 0 && !onlyDiscard {
				class.Labels[MountOptionsLabelKey] = strings.Join(old.MountOptions, ",")
			}
		}
	}
	return classes
}
