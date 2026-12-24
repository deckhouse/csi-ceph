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

package funcs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/go-cmp/cmp"
	snapv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	sv1 "k8s.io/api/storage/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/api/v1alpha2"
	oldApi "github.com/deckhouse/csi-ceph/hooks/go/api/v1alpha1"
)

const (
	ModuleNamespace = "d8-csi-ceph"

	LabelValueTrue  = "true"
	LabelValueFalse = "false"
	// LabelValueInProgress is on a VolumeSnapshotClass that uses the new secret
	// while its VolumeSnapshotContents may still use the old one.
	LabelValueInProgress = "in-progress"

	VSClassParametersClusterIDKey = "clusterID"

	CSISnapshotterSecretNameKey      = "csi.storage.k8s.io/snapshotter-secret-name"
	CSISnapshotterSecretNamespaceKey = "csi.storage.k8s.io/snapshotter-secret-namespace"

	VSCAnnotationDeletionSecretName      = "snapshot.storage.kubernetes.io/deletion-secret-name"
	VSCAnnotationDeletionSecretNamespace = "snapshot.storage.kubernetes.io/deletion-secret-namespace"

	BackupDateLabelKey   = "storage.deckhouse.io/backup-date"
	BackupSourceLabelKey = "storage.deckhouse.io/backup-source"

	ResourceKindLabelKey         = "storage.deckhouse.io/resource-kind"
	ResourceKindPersistentVolume = "PersistentVolume"

	// BackupAnnotationOperatorReplicas is on backups of releases that record the
	// replicas of prometheus-operator before they scale it to zero.
	BackupAnnotationOperatorReplicas = "storage.deckhouse.io/operator-replicas-recorded"

	// BackupAnnotationClaimChecked is on completed backups whose PV has been
	// checked for its claim before the CSI components came back.
	BackupAnnotationClaimChecked = "storage.deckhouse.io/pv-claim-checked"

	PVRecreatedSuccesfullyLabelKey = "storage.deckhouse.io/pv-recreated-successfully"

	PVAnnotationProvisionerDeletionSecretNamespace = "volume.kubernetes.io/provisioner-deletion-secret-namespace"
	PVAnnotationProvisionerDeletionSecretName      = "volume.kubernetes.io/provisioner-deletion-secret-name"
)

var (
	AllowedProvisioners = []string{
		"rbd.csi.ceph.com",
		"cephfs.csi.ceph.com",
	}
)

func NewKubeClient() (client.Client, error) {
	var config *rest.Config
	var err error

	config, err = clientcmd.BuildConfigFromFlags("", "")

	if err != nil {
		return nil, err
	}

	var (
		resourcesSchemeFuncs = []func(*apiruntime.Scheme) error{
			v1alpha1.AddToScheme,
			v1alpha2.AddToScheme,
			clientgoscheme.AddToScheme,
			extv1.AddToScheme,
			v1.AddToScheme,
			sv1.AddToScheme,
			snapv1.AddToScheme,
			oldApi.AddToScheme,
		}
	)

	scheme := apiruntime.NewScheme()
	for _, f := range resourcesSchemeFuncs {
		err = f(scheme)
		if err != nil {
			return nil, err
		}
	}

	clientOpts := client.Options{
		Scheme: scheme,
	}

	return client.New(config, clientOpts)
}

// MigrateVSClassesAndVSContentsToNewSecret first moves the classes to the new
// secret, then the contents, and marks the classes as migrated last. A content
// made from the old class in between is found by the list that follows, and one
// that comes even later, from a stale cache of the snapshot controller, by the
// next run: contents are checked whether or not their class is complete.
func MigrateVSClassesAndVSContentsToNewSecret(ctx context.Context, cl client.Client, migratedLabelKey, oldSecretPrefix, newSecretPrefix, logPrefix string) error {
	vsClassList := &snapv1.VolumeSnapshotClassList{}
	err := cl.List(ctx, vsClassList)
	if err != nil {
		fmt.Printf("[%s]: VolumeSnapshotClassList get error %s\n", logPrefix, err)
		return err
	}

	// switchErr waits for the contents of the classes that are switched already.
	switchErr := switchVSClasses(ctx, cl, vsClassList, migratedLabelKey, oldSecretPrefix, newSecretPrefix, logPrefix)

	switched := map[string]*snapv1.VolumeSnapshotClass{}
	for i := range vsClassList.Items {
		vsClass := &vsClassList.Items[i]
		label := vsClass.Labels[migratedLabelKey]
		if slices.Contains(AllowedProvisioners, vsClass.Driver) && (label == LabelValueTrue || label == LabelValueInProgress) {
			switched[vsClass.Name] = vsClass
		}
	}
	if len(switched) == 0 {
		return switchErr
	}

	vsContentList := &snapv1.VolumeSnapshotContentList{}
	err = cl.List(ctx, vsContentList)
	if err != nil {
		fmt.Printf("[%s]: VolumeSnapshotContentList get error %s\n", logPrefix, err)
		return errors.Join(switchErr, err)
	}
	err = migrateVSContents(ctx, cl, vsContentList, switched, migratedLabelKey, logPrefix)
	if err != nil {
		fmt.Printf("[%s]: VolumeSnapshotContent migration error %s\n", logPrefix, err)
		return errors.Join(switchErr, err)
	}

	for _, vsClass := range switched {
		if vsClass.Labels[migratedLabelKey] != LabelValueInProgress {
			continue
		}
		newVSClass := vsClass.DeepCopy()
		newVSClass.Labels[migratedLabelKey] = LabelValueTrue
		err = UpdateVolumeSnapshotClassIfNeeded(ctx, cl, vsClass, newVSClass, logPrefix)
		if err != nil {
			fmt.Printf("[%s]: VolumeSnapshotClass %s update error %s\n", logPrefix, vsClass.Name, err)
			return errors.Join(switchErr, err)
		}
		fmt.Printf("[%s]: VolumeSnapshotClass %s and VolumeSnapshotContent for it migrated\n", logPrefix, vsClass.Name)
	}

	return switchErr
}

// switchVSClasses moves the classes to the secrets of their connections and
// leaves the result in vsClassList.
func switchVSClasses(ctx context.Context, cl client.Client, vsClassList *snapv1.VolumeSnapshotClassList, migratedLabelKey, oldSecretPrefix, newSecretPrefix, logPrefix string) error {
	pending := 0
	for i := range vsClassList.Items {
		if vsClassNeedsMigration(&vsClassList.Items[i], migratedLabelKey, newSecretPrefix) {
			pending++
		}
	}
	if pending == 0 {
		fmt.Printf("[%s]: No VolumeSnapshotClasses to migrate\n", logPrefix)
		return nil
	}

	clusterConnections, err := ListClusterConnections(ctx, cl)
	if errors.Is(err, ErrConversionUnavailable) {
		// Only Helm can bring the webhook back. The scheduled hook migrates the
		// classes then.
		fmt.Printf("[%s]: WARNING: %d VolumeSnapshotClasses are not migrated yet, it will be retried: %s\n", logPrefix, pending, err)
		return nil
	}
	if err != nil {
		fmt.Printf("[%s]: CephClusterConnectionList get error %s\n", logPrefix, err)
		return err
	}

	for i := range vsClassList.Items {
		vsClass := &vsClassList.Items[i]
		if !vsClassNeedsMigration(vsClass, migratedLabelKey, newSecretPrefix) {
			continue
		}

		oldSecretName := vsClass.Parameters[CSISnapshotterSecretNameKey]
		clusterID := vsClass.Parameters[VSClassParametersClusterIDKey]
		clusterConnectionName := getClusterConnectionNameByOldSecretName(oldSecretName, oldSecretPrefix, clusterConnections)
		if clusterConnectionName == "" {
			clusterConnectionName = getClusterConnectionNameByClusterID(clusterID, clusterConnections)
		}

		newVSClass := vsClass.DeepCopy()
		if newVSClass.Labels == nil {
			newVSClass.Labels = map[string]string{}
		}
		if clusterConnectionName == "" {
			fmt.Printf("[%s]: cannot find CephClusterConnection for VolumeSnapshotClass %s by secret %s and clusterID %s. Labeling it with %s=%s and skipping\n", logPrefix, vsClass.Name, oldSecretName, clusterID, migratedLabelKey, LabelValueFalse)
			newVSClass.Labels[migratedLabelKey] = LabelValueFalse
		} else {
			newSecretName := newSecretPrefix + clusterConnectionName
			fmt.Printf("[%s]: New secret name for VolumeSnapshotClass %s is %s\n", logPrefix, vsClass.Name, newSecretName)
			newVSClass.Labels[migratedLabelKey] = LabelValueInProgress
			if newVSClass.Parameters == nil {
				newVSClass.Parameters = map[string]string{}
			}
			newVSClass.Parameters[CSISnapshotterSecretNameKey] = newSecretName
			newVSClass.Parameters[CSISnapshotterSecretNamespaceKey] = ModuleNamespace
		}

		err = UpdateVolumeSnapshotClassIfNeeded(ctx, cl, vsClass, newVSClass, logPrefix)
		if err != nil {
			fmt.Printf("[%s]: VolumeSnapshotClass %s update error %s\n", logPrefix, vsClass.Name, err)
			return err
		}
		vsClassList.Items[i] = *newVSClass
	}

	return nil
}

// vsClassNeedsMigration leaves out the classes the controller has made: they use
// a secret of this module from the start. Looking their connection up by
// clusterID could pick another connection to the same Ceph cluster.
func vsClassNeedsMigration(vsClass *snapv1.VolumeSnapshotClass, migratedLabelKey, newSecretPrefix string) bool {
	usesModuleSecret := vsClass.Parameters[CSISnapshotterSecretNamespaceKey] == ModuleNamespace &&
		strings.HasPrefix(vsClass.Parameters[CSISnapshotterSecretNameKey], newSecretPrefix)
	return slices.Contains(AllowedProvisioners, vsClass.Driver) &&
		vsClass.Labels[migratedLabelKey] != LabelValueTrue && !usesModuleSecret
}

func getClusterConnectionNameByClusterID(clusterID string, clusterConnections []ClusterConnection) string {
	if clusterID == "" {
		return ""
	}

	for _, cephClusterConnection := range clusterConnections {
		if cephClusterConnection.ClusterID == clusterID {
			return cephClusterConnection.Name
		}
	}

	return ""
}

func getClusterConnectionNameByOldSecretName(secretName, secretPrefix string, clusterConnections []ClusterConnection) string {
	if secretName == "" {
		return ""
	}

	cephClusterConnectionName := strings.TrimPrefix(secretName, secretPrefix)
	if cephClusterConnectionName == secretName {
		return ""
	}

	for _, cephClusterConnection := range clusterConnections {
		if cephClusterConnection.Name == cephClusterConnectionName {
			return cephClusterConnection.Name
		}
	}

	return ""
}

func UpdateVolumeSnapshotClassIfNeeded(ctx context.Context, cl client.Client, oldVSClass, newVSClass *snapv1.VolumeSnapshotClass, logPrefix string) error {
	if cmp.Equal(oldVSClass, newVSClass) {
		fmt.Printf("[%s]: VolumeSnapshotClass %s is up-to-date. Skipping update\n", logPrefix, oldVSClass.Name)
		return nil
	}

	fmt.Printf("[%s]: Updating VolumeSnapshotClass %s\n", logPrefix, oldVSClass.Name)
	err := cl.Update(ctx, newVSClass)
	if err != nil {
		return err
	}

	fmt.Printf("[%s]: VolumeSnapshotClass %s updated\n", logPrefix, oldVSClass.Name)
	return nil
}

// migrateVSContents moves the contents of the classes to the secrets the classes
// use. A content that has the label was moved once and is not touched again.
func migrateVSContents(ctx context.Context, cl client.Client, vsContentList *snapv1.VolumeSnapshotContentList, classes map[string]*snapv1.VolumeSnapshotClass, migratedLabelKey, logPrefix string) error {
	for i := range vsContentList.Items {
		vsContent := &vsContentList.Items[i]
		if !slices.Contains(AllowedProvisioners, vsContent.Spec.Driver) || vsContent.Spec.VolumeSnapshotClassName == nil {
			continue
		}
		vsClass := classes[*vsContent.Spec.VolumeSnapshotClassName]
		if vsClass == nil || vsContent.Labels[migratedLabelKey] == LabelValueTrue {
			continue
		}
		// A secret of this module is not a leftover of the ceph-csi module, even
		// when an administrator has pointed the class at another one since.
		if vsContent.Annotations[VSCAnnotationDeletionSecretNamespace] == ModuleNamespace {
			continue
		}

		newVSContent := vsContent.DeepCopy()
		if newVSContent.Labels == nil {
			newVSContent.Labels = map[string]string{}
		}
		newVSContent.Labels[migratedLabelKey] = LabelValueTrue
		if newVSContent.Annotations == nil {
			newVSContent.Annotations = map[string]string{}
		}
		newVSContent.Annotations[VSCAnnotationDeletionSecretName] = vsClass.Parameters[CSISnapshotterSecretNameKey]
		newVSContent.Annotations[VSCAnnotationDeletionSecretNamespace] = vsClass.Parameters[CSISnapshotterSecretNamespaceKey]

		err := UpdateVolumeSnapshotContentIfNeeded(ctx, cl, vsContent, newVSContent, logPrefix)
		if err != nil {
			return err
		}
		fmt.Printf("[%s]: VolumeSnapshotContent %s migrated\n", logPrefix, vsContent.Name)
	}

	return nil
}

func UpdateVolumeSnapshotContentIfNeeded(ctx context.Context, cl client.Client, oldVSContent, newVSContent *snapv1.VolumeSnapshotContent, logPrefix string) error {
	if cmp.Equal(oldVSContent, newVSContent) {
		fmt.Printf("[%s]: VolumeSnapshotContent %s doesn't need update\n", logPrefix, oldVSContent.Name)
		return nil
	}

	fmt.Printf("[%s]: Updating VolumeSnapshotContent %s\n", logPrefix, oldVSContent.Name)
	err := cl.Update(ctx, newVSContent)
	if err != nil {
		fmt.Printf("[%s]: VolumeSnapshotContent update error %s\n", logPrefix, err.Error())
		return err
	}

	fmt.Printf("[%s]: VolumeSnapshotContent %s updated\n", logPrefix, oldVSContent.Name)
	return nil
}

func listPendingPVBackups(ctx context.Context, cl client.Client, backupSourceName string) (*v1alpha1.CephMetadataBackupList, error) {
	cephMetadataBackupList := &v1alpha1.CephMetadataBackupList{}
	labels := map[string]string{
		BackupSourceLabelKey:           backupSourceName,
		ResourceKindLabelKey:           ResourceKindPersistentVolume,
		PVRecreatedSuccesfullyLabelKey: LabelValueFalse,
	}
	err := cl.List(ctx, cephMetadataBackupList, client.MatchingLabels(labels))
	return cephMetadataBackupList, err
}

// PVBackupTraces tells whether a migration has made PV backups, and whether one of
// a release that did not record the replicas of prometheus-operator has.
func PVBackupTraces(ctx context.Context, cl client.Client, backupSourceName string) (some, unrecorded bool, err error) {
	list := &v1alpha1.CephMetadataBackupList{}
	err = cl.List(ctx, list, client.MatchingLabels{BackupSourceLabelKey: backupSourceName, ResourceKindLabelKey: ResourceKindPersistentVolume})
	for i := range list.Items {
		some = true
		unrecorded = unrecorded || list.Items[i].Annotations[BackupAnnotationOperatorReplicas] == ""
	}
	return some, unrecorded, err
}

func PendingPVBackupNames(ctx context.Context, cl client.Client, backupSourceName string) ([]string, error) {
	cephMetadataBackupList, err := listPendingPVBackups(ctx, cl, backupSourceName)
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(cephMetadataBackupList.Items))
	for _, backup := range cephMetadataBackupList.Items {
		names = append(names, backup.Name)
	}
	return names, nil
}

func backedUpPV(backup *v1alpha1.CephMetadataBackup) (*v1.PersistentVolume, error) {
	data, err := base64.StdEncoding.DecodeString(backup.Spec.Data)
	if err != nil {
		return nil, fmt.Errorf("decode backup data: %w", err)
	}

	pv := &v1.PersistentVolume{}
	if err := json.Unmarshal(data, pv); err != nil {
		return nil, fmt.Errorf("unmarshal backup data: %w", err)
	}

	date := backup.Labels[BackupDateLabelKey]
	if date == "" || backup.Name != fmt.Sprintf("%s-%s-%s", date, strings.ToLower(ResourceKindPersistentVolume), pv.Name) {
		return nil, fmt.Errorf("backup name does not match the backed up PersistentVolume %s", pv.Name)
	}

	if pv.Spec.CSI == nil || !slices.Contains(AllowedProvisioners, pv.Spec.CSI.Driver) {
		return nil, fmt.Errorf("PersistentVolume %s is not a volume of the %v CSI drivers", pv.Name, AllowedProvisioners)
	}

	otherSources := pv.Spec.PersistentVolumeSource
	otherSources.CSI = nil
	if !reflect.DeepEqual(otherSources, v1.PersistentVolumeSource{}) {
		return nil, fmt.Errorf("PersistentVolume %s has a volume source besides CSI", pv.Name)
	}

	return pv, nil
}

const backupDateFormat = "20060102-150405"

func backupNameOf(backupTime time.Time, kind, name string) string {
	return fmt.Sprintf("%s-%s-%s", backupTime.Format(backupDateFormat), strings.ToLower(kind), name)
}

func pvBackupName(backupTime time.Time, name string) string {
	return backupNameOf(backupTime, ResourceKindPersistentVolume, name)
}

func BackupResource(ctx context.Context, cl client.Client, backupObj runtime.Object, backupTime time.Time, backupSourceName, logPrefix string) (string, error) {
	cleanObj := backupObj.DeepCopyObject()
	err := sanitizeObject(cleanObj)
	if err != nil {
		return "", fmt.Errorf("failed to sanitize object: %w", err)
	}

	datetime := backupTime.Format(backupDateFormat)
	metaObj, err := meta.Accessor(cleanObj)
	if err != nil {
		return "", fmt.Errorf("failed to get object metadata: %w", err)
	}

	gvk, err := apiutil.GVKForObject(cleanObj, cl.Scheme())
	if err != nil {
		return "", fmt.Errorf("failed to get GVK for object: %w", err)
	}
	resourceKind := gvk.Kind

	fmt.Printf("[%s]: Backup resource %s %s\n", logPrefix, resourceKind, metaObj.GetName())

	backupName := backupNameOf(backupTime, resourceKind, metaObj.GetName())
	fmt.Printf("[%s]: Backup name %s\n", logPrefix, backupName)

	cleanObj.GetObjectKind().SetGroupVersionKind(gvk)
	jsonBytes, err := json.Marshal(cleanObj)
	if err != nil {
		return "", fmt.Errorf("failed to marshal object: %w", err)
	}

	encoded := base64.StdEncoding.EncodeToString(jsonBytes)

	backup := &v1alpha1.CephMetadataBackup{
		ObjectMeta: metav1.ObjectMeta{
			Name: backupName,
			Labels: map[string]string{
				BackupDateLabelKey:   datetime,
				BackupSourceLabelKey: backupSourceName,
				ResourceKindLabelKey: resourceKind,
			},
			Annotations: map[string]string{BackupAnnotationOperatorReplicas: LabelValueTrue},
		},
		Spec: v1alpha1.CephMetadataBackupSpec{
			Data: encoded,
		},
	}

	err = retry.OnError(retry.DefaultBackoff, func(err error) bool {
		return true
	}, func() error {
		err := cl.Create(ctx, backup.DeepCopy())
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		// An earlier attempt of this run: the object may have changed since.
		existing := &v1alpha1.CephMetadataBackup{}
		if err := cl.Get(ctx, client.ObjectKeyFromObject(backup), existing); err != nil {
			return err
		}
		existing.Spec.Data = encoded
		return cl.Update(ctx, existing)
	})

	if err != nil {
		return "", fmt.Errorf("failed to create backup: %w", err)
	}

	fmt.Printf("[%s]: Resource successfully backed up with name %s\n", logPrefix, backupName)

	return backupName, nil
}

func sanitizeObject(obj runtime.Object) error {
	metaObj, err := meta.Accessor(obj)
	if err != nil {
		return fmt.Errorf("failed to get metadata: %w", err)
	}

	metaObj.SetResourceVersion("")
	metaObj.SetUID("")
	metaObj.SetCreationTimestamp(metav1.Time{})
	metaObj.SetDeletionTimestamp(nil)
	metaObj.SetDeletionGracePeriodSeconds(nil)
	metaObj.SetManagedFields(nil)
	metaObj.SetFinalizers(nil)

	return nil
}

// HasPVsToMigrate tells whether MigratePVsToNewSecret would change a PV of the class.
func HasPVsToMigrate(pvList *v1.PersistentVolumeList, scName, newSecretName string) bool {
	return slices.ContainsFunc(pvList.Items, func(pv v1.PersistentVolume) bool {
		if pv.Spec.CSI == nil || !slices.Contains(AllowedProvisioners, pv.Spec.CSI.Driver) || pv.Spec.StorageClassName != scName {
			return false
		}
		recreate, update := pvNeedsMigration(&pv, newSecretName)
		return recreate || update
	})
}

func MigratePVsToNewSecret(ctx context.Context, cl client.Client, pvList *v1.PersistentVolumeList, backupTime time.Time, scName, newSecretName, backupSourceName, logPrefix string) error {
	fmt.Printf("[%s]: Started migration PersistentVolumes to new secret %s in namespace %s\n", logPrefix, newSecretName, ModuleNamespace)

	for i := range pvList.Items {
		pv := &pvList.Items[i]
		if pv.Spec.CSI == nil {
			fmt.Printf("[%s]: PV %s doesn't have CSI field. Skipping\n", logPrefix, pv.Name)
			continue
		}

		if !slices.Contains(AllowedProvisioners, pv.Spec.CSI.Driver) {
			fmt.Printf("[%s]: PV %s has not allowed provisioner %s (allowed: %v). Skipping\n", logPrefix, pv.Name, pv.Spec.CSI.Driver, AllowedProvisioners)
			continue
		}

		if pv.Spec.StorageClassName != scName {
			fmt.Printf("[%s]: PV %s uses different storage class %s (expected: %s). Skipping\n", logPrefix, pv.Name, pv.Spec.StorageClassName, scName)
			continue
		}

		recreate, update := pvNeedsMigration(pv, newSecretName)
		if !recreate && !update {
			fmt.Printf("[%s]: PV %s doesn't need migration\n", logPrefix, pv.Name)
			continue
		}

		fmt.Printf("[%s]: Migrating PV %s, recreate: %v\n", logPrefix, pv.Name, recreate)
		if err := movePVToSecret(ctx, cl, pv, backupTime, newSecretName, backupSourceName, logPrefix); err != nil {
			fmt.Printf("[%s]: PV %s migration error %s\n", logPrefix, pv.Name, err)
			return err
		}
		fmt.Printf("[%s]: PV %s successfully migrated\n", logPrefix, pv.Name)
	}

	return nil
}

func DisableCSIComponents(ctx context.Context, cl client.Client, logPrefix string) error {

	deploymentList := &appsv1.DeploymentList{}
	err := cl.List(ctx, deploymentList, client.InNamespace(ModuleNamespace), client.MatchingLabels{"app": "csi-controller"})
	if err != nil {
		if client.IgnoreNotFound(err) == nil {
			fmt.Printf("[%s]: DeploymentList not found: %s. Skipping disabling CSI components\n", logPrefix, err.Error())
			return nil
		}
		fmt.Printf("[%s]: DeploymentList get error %s\n", logPrefix, err)
		return err
	}

	for _, deployment := range deploymentList.Items {
		fmt.Printf("[%s]: Deleting deployment csi-controller %s in namespace %s\n", logPrefix, deployment.Name, deployment.Namespace)

		deployment.SetFinalizers([]string{})
		err = cl.Update(ctx, &deployment)
		if err != nil {
			fmt.Printf("[%s]: Deployment update error %s\n", logPrefix, err)
			return err
		}

		err = cl.Delete(ctx, &deployment)
		if err != nil {
			fmt.Printf("[%s]: Deployment delete error %s\n", logPrefix, err)
			return err
		}
	}

	daemonSetList := &appsv1.DaemonSetList{}
	err = cl.List(ctx, daemonSetList, client.InNamespace(ModuleNamespace), client.MatchingLabels{"app": "csi-node"})
	if err != nil {
		fmt.Printf("[%s]: DaemonSetList get error %s\n", logPrefix, err)
		return err
	}

	for _, daemonSet := range daemonSetList.Items {
		fmt.Printf("[%s]: Deleting daemonset csi-node %s in namespace %s\n", logPrefix, daemonSet.Name, daemonSet.Namespace)

		daemonSet.SetFinalizers([]string{})
		err = cl.Update(ctx, &daemonSet)
		if err != nil {
			fmt.Printf("[%s]: DaemonSet update error %s\n", logPrefix, err)
			return err
		}

		err = cl.Delete(ctx, &daemonSet)
		if err != nil {
			fmt.Printf("[%s]: DaemonSet delete error %s\n", logPrefix, err)
			return err
		}
	}

	podLabelSelector := &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      "app",
				Operator: metav1.LabelSelectorOpIn,
				Values: []string{
					"csi-controller-cephfs",
					"csi-controller-rbd",
					"csi-node-cephfs",
					"csi-node-rbd",
				},
			},
		},
	}

	podSelector, err := metav1.LabelSelectorAsSelector(podLabelSelector)
	if err != nil {
		return err
	}

	err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		podList := &v1.PodList{}

		err = cl.List(ctx, podList, client.InNamespace(ModuleNamespace), client.MatchingLabelsSelector{Selector: podSelector})
		if err != nil {
			fmt.Printf("[%s]: PodList get error %s\n", logPrefix, err)
			return false, err
		}

		if len(podList.Items) == 0 {
			return true, nil
		}

		fmt.Printf("[%s]: Waiting for all pods to be deleted\n", logPrefix)
		return false, nil
	})

	if err != nil {
		fmt.Printf("[%s]: Waiting for all pods to be deleted error: %s\n", logPrefix, err)
		return err
	}

	fmt.Printf("[%s]: All pods are deleted\n", logPrefix)

	return nil
}

func setRecreateLabelToBackupResource(ctx context.Context, cl client.Client, backupName, labelValue string) error {
	cephMetadataBackup := &v1alpha1.CephMetadataBackup{}
	err := cl.Get(ctx, types.NamespacedName{Name: backupName}, cephMetadataBackup)
	if err != nil {
		return err
	}

	if cephMetadataBackup.Labels == nil {
		cephMetadataBackup.Labels = make(map[string]string)
	}

	cephMetadataBackup.Labels[PVRecreatedSuccesfullyLabelKey] = labelValue
	err = cl.Update(ctx, cephMetadataBackup)
	if err != nil {
		return err
	}

	return nil
}
