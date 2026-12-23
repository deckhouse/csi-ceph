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

package funcs

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/csi-ceph/api/v1alpha1"
)

const (
	// PVAnnotationOriginalReclaimPolicy is written together with the Retain
	// policy of the migration. Retain without it belongs to an administrator, or
	// to a release that did not write it, and is never changed.
	PVAnnotationOriginalReclaimPolicy = "storage.deckhouse.io/ceph-migration-original-reclaim-policy"

	pvDeletionTimeout = 3 * time.Minute
	pvAttempts        = 10
)

// PVDeletionPollInterval is a variable for the tests.
var PVDeletionPollInterval = 5 * time.Second

type originalReclaimPolicy struct {
	Policy v1.PersistentVolumeReclaimPolicy `json:"policy"`
	// UID is the PV the policy was taken from. A copy of the annotation on
	// another PV, one created from an exported manifest for example, says nothing.
	UID types.UID `json:"uid"`
}

func markedReclaimPolicy(pv *v1.PersistentVolume) (v1.PersistentVolumeReclaimPolicy, bool) {
	var original originalReclaimPolicy
	if err := json.Unmarshal([]byte(pv.Annotations[PVAnnotationOriginalReclaimPolicy]), &original); err != nil {
		return "", false
	}
	if original.UID == "" || original.UID != pv.UID || pv.Spec.PersistentVolumeReclaimPolicy != v1.PersistentVolumeReclaimRetain {
		return "", false
	}
	known := original.Policy == v1.PersistentVolumeReclaimDelete || original.Policy == v1.PersistentVolumeReclaimRecycle
	return original.Policy, known
}

// beforeMigration returns the PV without what the migration writes on it.
func beforeMigration(pv *v1.PersistentVolume) *v1.PersistentVolume {
	original := pv.DeepCopy()
	if policy, marked := markedReclaimPolicy(pv); marked {
		original.Spec.PersistentVolumeReclaimPolicy = policy
	}
	delete(original.Annotations, PVAnnotationOriginalReclaimPolicy)
	return original
}

// PVRestore is a PersistentVolume with pending backups.
type PVRestore struct {
	PV *v1.PersistentVolume
	// backups has the newest one first.
	backups []string
}

// PendingPVRestores reads the pending backups and changes nothing. Of several
// backups of one PV the newest counts: it was made last before a deletion, of
// the volume that had the name then, and has its latest claim and secrets. When
// others of this volume disagree on the reclaim policy the PV gets Retain, also
// newer ones that are complete: a run may have failed before it completed all of
// them. The ones of another volume stay pending for the administrator.
func PendingPVRestores(ctx context.Context, cl client.Client, backupSourceName, logPrefix string) ([]PVRestore, error) {
	list := &v1alpha1.CephMetadataBackupList{}
	err := cl.List(ctx, list, client.MatchingLabels{BackupSourceLabelKey: backupSourceName, ResourceKindLabelKey: ResourceKindPersistentVolume})
	if err != nil {
		return nil, fmt.Errorf("list PV backups: %w", err)
	}
	slices.SortFunc(list.Items, func(a, b v1alpha1.CephMetadataBackup) int {
		return cmp.Or(cmp.Compare(b.Labels[BackupDateLabelKey], a.Labels[BackupDateLabelKey]), cmp.Compare(a.Name, b.Name))
	})

	byName := map[string]*PVRestore{}
	completed := map[string][]*v1.PersistentVolume{}
	for i := range list.Items {
		backup := &list.Items[i]
		pending := backup.Labels[PVRecreatedSuccesfullyLabelKey] == LabelValueFalse
		pv, err := backedUpPV(backup)
		if err != nil && !pending {
			continue
		}
		if err != nil {
			fmt.Printf("[%s]: Skipping backup %s: %s\n", logPrefix, backup.Name, err)
			continue
		}
		restore := byName[pv.Name]
		if !pending {
			if restore == nil {
				completed[pv.Name] = append(completed[pv.Name], pv)
			}
			continue
		}
		if restore == nil {
			restore = &PVRestore{PV: beforeMigration(pv), backups: []string{backup.Name}}
			for _, newer := range completed[pv.Name] {
				if sameVolume(newer, pv) == nil && newer.Spec.PersistentVolumeReclaimPolicy != restore.PV.Spec.PersistentVolumeReclaimPolicy {
					fmt.Printf("[%s]: WARNING: a completed backup of PV %s is newer than %s and has another reclaim policy, using Retain\n", logPrefix, pv.Name, backup.Name)
					restore.PV.Spec.PersistentVolumeReclaimPolicy = v1.PersistentVolumeReclaimRetain
				}
			}
			byName[pv.Name] = restore
			continue
		}
		if err := sameVolume(pv, restore.PV); err != nil {
			fmt.Printf("[%s]: WARNING: the CephMetadataBackup %s is of another volume than the newer %s, restore PV %s from it by hand if it is needed: %s\n", logPrefix, backup.Name, restore.backups[0], pv.Name, err)
			continue
		}
		restore.backups = append(restore.backups, backup.Name)
		if restore.PV.Spec.PersistentVolumeReclaimPolicy != pv.Spec.PersistentVolumeReclaimPolicy {
			fmt.Printf("[%s]: WARNING: the backups %v of PV %s have different reclaim policies, using Retain\n", logPrefix, restore.backups, pv.Name)
			restore.PV.Spec.PersistentVolumeReclaimPolicy = v1.PersistentVolumeReclaimRetain
		}
	}

	restores := make([]PVRestore, 0, len(byName))
	for _, restore := range byName {
		restores = append(restores, *restore)
	}
	slices.SortFunc(restores, func(a, b PVRestore) int { return cmp.Compare(a.PV.Name, b.PV.Name) })
	return restores, nil
}

// RestorePVs brings back the PersistentVolumes an interrupted migration left
// deleted, being deleted or with its Retain policy, and returns the ones it has
// dealt with. The CSI components have to be stopped: a provisioner deletes the
// image of a Released PV as soon as its policy is Delete. A name that another
// volume has taken is left to the administrator with the backup pending.
func RestorePVs(ctx context.Context, cl client.Client, restores []PVRestore, logPrefix string) ([]PVRestore, error) {
	restored := make([]PVRestore, 0, len(restores))
	for _, restore := range restores {
		fmt.Printf("[%s]: Restoring PV %s from the backups %v\n", logPrefix, restore.PV.Name, restore.backups)
		conflict, err := restorePV(ctx, cl, restore.PV, restore.backups[0], backedUpOrMigratedSecretRef, logPrefix)
		if err != nil {
			return nil, fmt.Errorf("restore PV %s from the CephMetadataBackup %s: %w", restore.PV.Name, restore.backups[0], err)
		}
		if conflict != nil {
			fmt.Printf("[%s]: WARNING: PV %s is not restored and the CephMetadataBackups %v stay pending: %s\n", logPrefix, restore.PV.Name, restore.backups, conflict)
			continue
		}
		restored = append(restored, restore)
	}
	return restored, nil
}

// CompleteRestoredPVs marks the backups of the restored PersistentVolumes. It is
// for the end of the migration, before the drivers are marked: until then a failed
// run needs the backups. listed is what the migration has worked on. A volume that
// has vanished since then keeps its backups pending and fails the run, so that the
// next one restores it, with Retain: whoever has deleted it may have changed the
// policy before. A Released one is not used by anything and stays deleted.
func CompleteRestoredPVs(ctx context.Context, cl client.Client, listed *v1.PersistentVolumeList, restored []PVRestore, logPrefix string) error {
	if len(restored) == 0 {
		return nil
	}
	pvList := &v1.PersistentVolumeList{}
	if err := cl.List(ctx, pvList); err != nil {
		return fmt.Errorf("list PVs: %w", err)
	}
	alive := map[string]*v1.PersistentVolume{}
	for i := range pvList.Items {
		alive[pvList.Items[i].Name] = &pvList.Items[i]
	}
	released := map[string]bool{}
	for _, pv := range listed.Items {
		released[pv.Name] = pv.Status.Phase == v1.VolumeReleased || pv.Status.Phase == v1.VolumeFailed
	}

	var errs []error
	for _, restore := range restored {
		name := restore.PV.Name
		pv := alive[name]
		switch {
		case pv == nil && released[name]:
			fmt.Printf("[%s]: WARNING: PV %s was Released and has been deleted during the migration, it is not created anew. Its volume in Ceph is %s\n", logPrefix, name, restore.PV.Spec.CSI.VolumeHandle)
		case pv == nil || pv.DeletionTimestamp != nil || sameVolume(pv, restore.PV) != nil:
			if err := setBackupReclaimPolicy(ctx, cl, restore.backups[0], v1.PersistentVolumeReclaimRetain); err != nil {
				errs = append(errs, err)
			}
			errs = append(errs, fmt.Errorf("the restored PV %s is gone or being deleted again", name))
			continue
		}
		// The newest one goes first, and the others wait for it. With an older one
		// completed before it, the next run would not see that they disagree on
		// the policy.
		for _, backup := range restore.backups {
			fmt.Printf("[%s]: Updating backup %s with %s=%s\n", logPrefix, backup, PVRecreatedSuccesfullyLabelKey, LabelValueTrue)
			if err := setRecreateLabelToBackupResource(ctx, cl, backup, LabelValueTrue); err != nil {
				errs = append(errs, fmt.Errorf("update CephMetadataBackup %s: %w", backup, err))
				break
			}
		}
	}
	return errors.Join(errs...)
}

// restorePV makes the cluster have want. A live PV of the same volume only gets
// back the reclaim policy the migration has recorded on it, or Retain when it
// has no claim or want has another policy, one that is being deleted is waited for and created anew. The
// first result says why another PV of this name is in the way, it is not touched
// then.
func restorePV(ctx context.Context, cl client.Client, want *v1.PersistentVolume, backupName string, sameRef func(ref, want *v1.SecretReference) bool, logPrefix string) (conflict, err error) {
	want = want.DeepCopy()
	for range pvAttempts {
		existing := &v1.PersistentVolume{}
		err := cl.Get(ctx, types.NamespacedName{Name: want.Name}, existing)
		if apierrors.IsNotFound(err) {
			pv := want.DeepCopy()
			if err := retainWithoutClaim(ctx, cl, pv, logPrefix); err != nil {
				return nil, err
			}
			err = cl.Create(ctx, pv)
			if apierrors.IsAlreadyExists(err) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("create PV %s: %w", want.Name, err)
			}
			fmt.Printf("[%s]: PV %s created\n", logPrefix, want.Name)
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("get PV %s: %w", want.Name, err)
		}

		if err := sameVolume(existing, want); err != nil {
			return fmt.Errorf("existing PV %s is not the migrated volume: %w", want.Name, err), nil
		}
		if !sameRef(existing.Spec.CSI.NodeStageSecretRef, want.Spec.CSI.NodeStageSecretRef) ||
			!sameRef(existing.Spec.CSI.ControllerExpandSecretRef, want.Spec.CSI.ControllerExpandSecretRef) {
			return fmt.Errorf("existing PV %s references other secrets than the migration expects", want.Name), nil
		}

		original := beforeMigration(existing)
		policy := &original.Spec.PersistentVolumeReclaimPolicy
		_, marked := markedReclaimPolicy(existing)
		if *policy != want.Spec.PersistentVolumeReclaimPolicy {
			fmt.Printf("[%s]: WARNING: PV %s has the reclaim policy %s, its backups lead to %s; it gets Retain, check which one it needs\n", logPrefix, want.Name, *policy, want.Spec.PersistentVolumeReclaimPolicy)
			*policy = v1.PersistentVolumeReclaimRetain
		}

		if existing.DeletionTimestamp == nil {
			if err := retainWithoutClaim(ctx, cl, original, logPrefix); err != nil {
				return nil, err
			}
			if !marked && *policy == existing.Spec.PersistentVolumeReclaimPolicy {
				return nil, nil
			}
			_, err := patchPV(ctx, cl, existing, map[string]any{"annotations": map[string]any{PVAnnotationOriginalReclaimPolicy: nil}}, policy)
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("restore the reclaim policy of PV %s: %w", want.Name, err)
			}
			return nil, nil
		}

		if err := waitPVDeleted(ctx, cl, existing, want, backupName, logPrefix); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("PV %s keeps changing", want.Name)
}

// retainWithoutClaim sets Retain on a PV unless its claim is there. Without the
// claim the PV is or becomes Released, and with Delete the provisioner deletes
// the volume in Ceph. It does not matter who has deleted the claim and when: the
// migration may have been the reason, a leftover image can be deleted later and
// a deleted one cannot be brought back. A claimRef without a UID does not tell
// which claim is meant, so it does not count either.
func retainWithoutClaim(ctx context.Context, cl client.Client, pv *v1.PersistentVolume, logPrefix string) error {
	if pv.Spec.PersistentVolumeReclaimPolicy == v1.PersistentVolumeReclaimRetain {
		return nil
	}
	claim := "of no claim"
	if ref := pv.Spec.ClaimRef; ref != nil {
		claim = fmt.Sprintf("of the claim %s/%s (UID %q), which does not exist", ref.Namespace, ref.Name, ref.UID)
		pvc := &v1.PersistentVolumeClaim{}
		err := cl.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, pvc)
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("get the claim %s/%s of PV %s: %w", ref.Namespace, ref.Name, pv.Name, err)
		}
		if err == nil && ref.UID != "" && pvc.UID == ref.UID {
			return nil
		}
	}
	fmt.Printf("[%s]: WARNING: PV %s is %s. It gets the reclaim policy Retain instead of %s so that its volume in Ceph is not deleted; delete the PV and the volume by hand if they are not needed\n",
		logPrefix, pv.Name, claim, pv.Spec.PersistentVolumeReclaimPolicy)
	pv.Spec.PersistentVolumeReclaimPolicy = v1.PersistentVolumeReclaimRetain
	return nil
}

// RetainUnclaimedPVs is the last step before the CSI components come back. It
// sets Retain on every PV without a claim that has a backup, whatever its label
// says: this run or one of an earlier release has deleted and created the PV,
// and its claim may have been lost while there was no PV. PVs without a backup
// are not touched.
//
// Later, with the provisioner at work, a PV without a claim is on its way to be
// deleted as its owner wants, and Retain would leave the volume behind. So a PV of
// runningDrivers is left alone once a run has checked it. The controller alone
// proves nothing: an earlier release may have brought it back unchecked, and its
// pod may not have started yet.
func RetainUnclaimedPVs(ctx context.Context, cl client.Client, backupSourceName string, runningDrivers []string, logPrefix string) error {
	backups := &v1alpha1.CephMetadataBackupList{}
	err := cl.List(ctx, backups, client.MatchingLabels{BackupSourceLabelKey: backupSourceName, ResourceKindLabelKey: ResourceKindPersistentVolume})
	if err != nil {
		return fmt.Errorf("list PV backups: %w", err)
	}
	type volume struct{ name, driver, handle string }
	backedUp := map[volume]bool{}
	var unchecked []*v1alpha1.CephMetadataBackup
	for i := range backups.Items {
		backup := &backups.Items[i]
		pv, err := backedUpPV(backup)
		if err != nil {
			continue
		}
		checked := backup.Annotations[BackupAnnotationClaimChecked] == LabelValueTrue
		if checked && slices.Contains(runningDrivers, pv.Spec.CSI.Driver) {
			continue
		}
		backedUp[volume{pv.Name, pv.Spec.CSI.Driver, pv.Spec.CSI.VolumeHandle}] = true
		// A pending backup may still be restored, and is checked again after that.
		if !checked && backup.Labels[PVRecreatedSuccesfullyLabelKey] == LabelValueTrue {
			unchecked = append(unchecked, backup)
		}
	}
	if len(backedUp) == 0 {
		return nil
	}

	pvList := &v1.PersistentVolumeList{}
	if err := cl.List(ctx, pvList); err != nil {
		return fmt.Errorf("list PVs: %w", err)
	}
	for i := range pvList.Items {
		pv := &pvList.Items[i]
		for attempt := 0; pv.Spec.CSI != nil && backedUp[volume{pv.Name, pv.Spec.CSI.Driver, pv.Spec.CSI.VolumeHandle}]; attempt++ {
			original := pv.Spec.PersistentVolumeReclaimPolicy
			safe := pv.DeepCopy()
			if err := retainWithoutClaim(ctx, cl, safe, logPrefix); err != nil {
				return err
			}
			if safe.Spec.PersistentVolumeReclaimPolicy == original {
				break
			}
			_, err := patchPV(ctx, cl, pv, map[string]any{}, &safe.Spec.PersistentVolumeReclaimPolicy)
			if err == nil || apierrors.IsNotFound(err) {
				break
			}
			if !apierrors.IsConflict(err) || attempt == pvAttempts {
				return fmt.Errorf("set Retain on PV %s: %w", pv.Name, err)
			}
			fresh := &v1.PersistentVolume{}
			err = cl.Get(ctx, types.NamespacedName{Name: pv.Name}, fresh)
			if apierrors.IsNotFound(err) {
				break
			}
			if err != nil {
				return fmt.Errorf("get PV %s: %w", pv.Name, err)
			}
			pv = fresh
		}
	}

	for _, backup := range unchecked {
		patch := client.MergeFrom(backup.DeepCopy())
		if backup.Annotations == nil {
			backup.Annotations = map[string]string{}
		}
		backup.Annotations[BackupAnnotationClaimChecked] = LabelValueTrue
		if err := cl.Patch(ctx, backup, patch); err != nil {
			// The PV is safe, the next run only checks it once more.
			fmt.Printf("[%s]: WARNING: update CephMetadataBackup %s: %s\n", logPrefix, backup.Name, err)
		}
	}
	return nil
}

// patchPV changes the PV only while it is exactly the object that was read, and
// returns the result.
func patchPV(ctx context.Context, cl client.Client, pv *v1.PersistentVolume, metadata map[string]any, policy *v1.PersistentVolumeReclaimPolicy) (*v1.PersistentVolume, error) {
	metadata["uid"], metadata["resourceVersion"] = pv.UID, pv.ResourceVersion
	body := map[string]any{"metadata": metadata}
	if policy != nil {
		body["spec"] = map[string]any{"persistentVolumeReclaimPolicy": *policy}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	patched := pv.DeepCopy()
	return patched, cl.Patch(ctx, patched, client.RawPatch(types.MergePatchType, raw))
}

// waitPVDeleted removes the finalizers that keep last, the PV as it was when it
// was deleted, and waits until it is gone. A PV of the same name with another UID
// is not touched. The policy may change until the end: every state is compared
// with want before the finalizers are removed from exactly this state. An update
// in between costs one poll, and the timeout limits them.
func waitPVDeleted(ctx context.Context, cl client.Client, last, want *v1.PersistentVolume, backupName, logPrefix string) error {
	name, uid := last.Name, last.UID
	return wait.PollUntilContextTimeout(ctx, PVDeletionPollInterval, pvDeletionTimeout, true, func(ctx context.Context) (bool, error) {
		for {
			pv := &v1.PersistentVolume{}
			err := cl.Get(ctx, types.NamespacedName{Name: name}, pv)
			if apierrors.IsNotFound(err) || err == nil && pv.UID != uid {
				fmt.Printf("[%s]: PersistentVolume %s deleted\n", logPrefix, name)
				if len(last.Finalizers) == 0 {
					return true, nil
				}
				// Somebody else has removed the finalizers, and may have
				// changed the policy before.
				return true, retainInBackup(ctx, cl, want, backupName, logPrefix)
			}
			if err != nil {
				return false, fmt.Errorf("get PV %s: %w", name, err)
			}
			last = pv
			if beforeMigration(pv).Spec.PersistentVolumeReclaimPolicy != want.Spec.PersistentVolumeReclaimPolicy {
				if err := retainInBackup(ctx, cl, want, backupName, logPrefix); err != nil {
					return false, err
				}
			}

			fmt.Printf("[%s]: Waiting for PV %s to be deleted, finalizers %v\n", logPrefix, name, pv.Finalizers)
			if len(pv.Finalizers) == 0 {
				return false, nil
			}
			_, err = patchPV(ctx, cl, pv, map[string]any{"finalizers": []string{}}, nil)
			if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf("remove finalizers of PV %s: %w", name, err)
			}
			// The API server deletes it at once.
			last.Finalizers = nil
		}
	})
}

// retainInBackup sets Retain on want and first in its backup: once the PV is gone
// only the backup tells the policy to the next run.
func retainInBackup(ctx context.Context, cl client.Client, want *v1.PersistentVolume, backupName, logPrefix string) error {
	if want.Spec.PersistentVolumeReclaimPolicy == v1.PersistentVolumeReclaimRetain {
		return nil
	}
	fmt.Printf("[%s]: WARNING: the reclaim policy of PV %s has changed or is not certain, it is created anew with Retain instead of %s\n", logPrefix, want.Name, want.Spec.PersistentVolumeReclaimPolicy)
	if err := setBackupReclaimPolicy(ctx, cl, backupName, v1.PersistentVolumeReclaimRetain); err != nil {
		return err
	}
	want.Spec.PersistentVolumeReclaimPolicy = v1.PersistentVolumeReclaimRetain
	return nil
}

// movePVToSecret moves the PV to the new secret. Every attempt reads it again:
// listed may have changed or been replaced by another volume of the same name.
func movePVToSecret(ctx context.Context, cl client.Client, listed *v1.PersistentVolume, backupTime time.Time, newSecretName, backupSourceName, logPrefix string) error {
	known := listed
	for range pvAttempts {
		current := &v1.PersistentVolume{}
		err := cl.Get(ctx, types.NamespacedName{Name: listed.Name}, current)
		gone := apierrors.IsNotFound(err)
		if err != nil && !gone {
			return fmt.Errorf("get PV %s: %w", listed.Name, err)
		}
		if gone && (known.Status.Phase == v1.VolumeReleased || known.Status.Phase == v1.VolumeFailed) {
			// Nothing uses it, and somebody has just deleted it.
			fmt.Printf("[%s]: WARNING: PV %s was Released and has been deleted during the migration, it is not created anew. Its volume in Ceph is %s\n", logPrefix, listed.Name, listed.Spec.CSI.VolumeHandle)
			return client.IgnoreNotFound(setRecreateLabelToBackupResource(ctx, cl, pvBackupName(backupTime, listed.Name), LabelValueTrue))
		}
		if gone {
			current = known.DeepCopy()
		} else if err := sameVolume(current, listed); err != nil {
			return fmt.Errorf("PV %s was replaced during the migration: %w", listed.Name, err)
		}
		known = current

		recreate, update := pvNeedsMigration(current, newSecretName)
		if recreate || gone {
			done, err := recreatePV(ctx, cl, current, gone, backupTime, newSecretName, backupSourceName, logPrefix)
			if done || err != nil {
				return err
			}
			continue
		}
		if !update {
			return nil
		}
		current = beforeMigration(current)
		if err := retainWithoutClaim(ctx, cl, current, logPrefix); err != nil {
			return err
		}
		setDeletionSecret(current, newSecretName)
		err = cl.Update(ctx, current)
		if err == nil || !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return fmt.Errorf("PV %s keeps changing", listed.Name)
}

// recreatePV replaces the PV, whose secret references are immutable. It returns
// false when the PV has changed since it was read.
func recreatePV(ctx context.Context, cl client.Client, current *v1.PersistentVolume, gone bool, backupTime time.Time, newSecretName, backupSourceName, logPrefix string) (bool, error) {
	original := beforeMigration(current)
	if gone && original.Spec.PersistentVolumeReclaimPolicy != v1.PersistentVolumeReclaimRetain {
		// Whoever has deleted it may have changed the policy before.
		fmt.Printf("[%s]: WARNING: PV %s has been deleted during the migration, it is created anew with the reclaim policy Retain instead of %s\n", logPrefix, current.Name, original.Spec.PersistentVolumeReclaimPolicy)
		original.Spec.PersistentVolumeReclaimPolicy = v1.PersistentVolumeReclaimRetain
	}
	backupName, err := BackupResource(ctx, cl, original, backupTime, backupSourceName, logPrefix)
	if err != nil {
		return false, fmt.Errorf("back up PV %s: %w", current.Name, err)
	}
	if err := setRecreateLabelToBackupResource(ctx, cl, backupName, LabelValueFalse); err != nil {
		return false, fmt.Errorf("update CephMetadataBackup %s: %w", backupName, err)
	}

	if !gone {
		var mark any
		if policy := original.Spec.PersistentVolumeReclaimPolicy; policy != v1.PersistentVolumeReclaimRetain {
			raw, err := json.Marshal(originalReclaimPolicy{Policy: policy, UID: current.UID})
			if err != nil {
				return false, err
			}
			mark = string(raw)
		}
		retain := v1.PersistentVolumeReclaimRetain
		// The finalizers stay until the PV is being deleted: the controller of
		// kubernetes.io/pv-protection would only put its own back.
		patched, err := patchPV(ctx, cl, current, map[string]any{"annotations": map[string]any{PVAnnotationOriginalReclaimPolicy: mark}}, &retain)
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("prepare PV %s for the deletion: %w", current.Name, err)
		}

		err = cl.Delete(ctx, patched.DeepCopy(), client.Preconditions{UID: &patched.UID, ResourceVersion: &patched.ResourceVersion})
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			// Somebody else has changed, replaced or deleted it.
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("delete PV %s: %w", current.Name, err)
		}
		if err := waitPVDeleted(ctx, cl, patched, original, backupName, logPrefix); err != nil {
			return false, fmt.Errorf("wait for the deletion of PV %s: %w", current.Name, err)
		}
	}

	newPV := original
	newPV.ResourceVersion = ""
	newPV.UID = ""
	newPV.CreationTimestamp = metav1.Time{}
	newPV.DeletionTimestamp = nil
	newPV.DeletionGracePeriodSeconds = nil
	for _, ref := range []*v1.SecretReference{newPV.Spec.CSI.NodeStageSecretRef, newPV.Spec.CSI.ControllerExpandSecretRef} {
		if ref != nil {
			ref.Namespace, ref.Name = ModuleNamespace, newSecretName
		}
	}
	setDeletionSecret(newPV, newSecretName)

	conflict, err := restorePV(ctx, cl, newPV, backupName, sameSecretRef, logPrefix)
	if err != nil {
		return false, err
	}
	if conflict != nil {
		return false, conflict
	}
	if err := setRecreateLabelToBackupResource(ctx, cl, backupName, LabelValueTrue); err != nil {
		return false, fmt.Errorf("update CephMetadataBackup %s: %w", backupName, err)
	}
	return true, nil
}

// pvNeedsMigration tells whether the PV has to be created anew for other secret
// references, or only needs other annotations.
func pvNeedsMigration(pv *v1.PersistentVolume, newSecretName string) (recreate, update bool) {
	for _, ref := range []*v1.SecretReference{pv.Spec.CSI.NodeStageSecretRef, pv.Spec.CSI.ControllerExpandSecretRef} {
		if ref != nil && (ref.Namespace != ModuleNamespace || ref.Name != newSecretName) {
			recreate = true
		}
	}
	update = pv.Annotations[PVAnnotationProvisionerDeletionSecretNamespace] != ModuleNamespace ||
		pv.Annotations[PVAnnotationProvisionerDeletionSecretName] != newSecretName
	return recreate, update
}

func setDeletionSecret(pv *v1.PersistentVolume, secretName string) {
	if pv.Annotations == nil {
		pv.Annotations = map[string]string{}
	}
	pv.Annotations[PVAnnotationProvisionerDeletionSecretNamespace] = ModuleNamespace
	pv.Annotations[PVAnnotationProvisionerDeletionSecretName] = secretName
}

func setBackupReclaimPolicy(ctx context.Context, cl client.Client, name string, policy v1.PersistentVolumeReclaimPolicy) error {
	backup := &v1alpha1.CephMetadataBackup{}
	if err := cl.Get(ctx, types.NamespacedName{Name: name}, backup); err != nil {
		return fmt.Errorf("get CephMetadataBackup %s: %w", name, err)
	}
	pv, err := backedUpPV(backup)
	if err != nil {
		return fmt.Errorf("CephMetadataBackup %s: %w", name, err)
	}
	pv.Spec.PersistentVolumeReclaimPolicy = policy
	raw, err := json.Marshal(pv)
	if err != nil {
		return err
	}
	backup.Spec.Data = base64.StdEncoding.EncodeToString(raw)
	if err := cl.Update(ctx, backup); err != nil {
		return fmt.Errorf("update CephMetadataBackup %s: %w", name, err)
	}
	return nil
}

// sameVolume reports how pv differs from the volume and the claim of want. The
// PV controller fills in the UID of a claimRef that has none, and binds a PV
// without a claimRef.
func sameVolume(pv, want *v1.PersistentVolume) error {
	if pv.Spec.CSI == nil || want.Spec.CSI == nil {
		return errors.New("it is not a CSI volume")
	}
	if pv.Spec.CSI.Driver != want.Spec.CSI.Driver || pv.Spec.CSI.VolumeHandle != want.Spec.CSI.VolumeHandle {
		return fmt.Errorf("it is the volume %s of %s, want %s of %s",
			pv.Spec.CSI.VolumeHandle, pv.Spec.CSI.Driver, want.Spec.CSI.VolumeHandle, want.Spec.CSI.Driver)
	}

	ref, wantRef := pv.Spec.ClaimRef, want.Spec.ClaimRef
	if wantRef == nil {
		return nil
	}
	if ref == nil {
		return fmt.Errorf("it has no claimRef, want %s/%s", wantRef.Namespace, wantRef.Name)
	}
	if ref.Namespace != wantRef.Namespace || ref.Name != wantRef.Name ||
		ref.UID != "" && wantRef.UID != "" && ref.UID != wantRef.UID {
		return fmt.Errorf("it belongs to the claim %s/%s (UID %q), want %s/%s (UID %q)",
			ref.Namespace, ref.Name, ref.UID, wantRef.Namespace, wantRef.Name, wantRef.UID)
	}
	return nil
}

// backedUpOrMigratedSecretRef accepts the reference of the backup and a secret
// of this module, which the migration or an administrator has moved the PV to.
func backedUpOrMigratedSecretRef(ref, want *v1.SecretReference) bool {
	return sameSecretRef(ref, want) || ref != nil && want != nil && ref.Namespace == ModuleNamespace
}

func sameSecretRef(ref, want *v1.SecretReference) bool {
	if ref == nil || want == nil {
		return ref == want
	}

	return *ref == *want
}
