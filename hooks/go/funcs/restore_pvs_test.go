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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/sds-common-lib/crdtest"
)

const (
	pvProtection   = "kubernetes.io/pv-protection"
	restoredPVName = "pvc-a"
	deletePolicy   = v1.PersistentVolumeReclaimDelete
	retainPolicy   = v1.PersistentVolumeReclaimRetain
)

type pvChange func(*v1.PersistentVolume)

func withRetain(pv *v1.PersistentVolume) { pv.Spec.PersistentVolumeReclaimPolicy = retainPolicy }

// marked is what the PATCH of the migration leaves on a PV with Delete.
func marked(uid string) pvChange {
	return func(pv *v1.PersistentVolume) {
		pv.Spec.PersistentVolumeReclaimPolicy = retainPolicy
		pv.Annotations[PVAnnotationOriginalReclaimPolicy] = fmt.Sprintf(`{"policy":"Delete","uid":%q}`, uid)
	}
}

func otherHandle(pv *v1.PersistentVolume) { pv.Spec.CSI.VolumeHandle = "other" }

// interruptedPV is the PV as it was before the migration, with changes.
func interruptedPV(changes ...pvChange) *v1.PersistentVolume {
	pv := migratePV(restoredPVName, "d8-ceph-csi", migrateOldSecret)
	pv.Spec.ClaimRef.UID = "claim-uid"
	for _, change := range changes {
		change(pv)
	}
	return pv
}

func leftPV(changes ...pvChange) *v1.PersistentVolume {
	pv := interruptedPV(changes...)
	pv.UID = "left-uid"
	return pv
}

func claim(uid types.UID) *v1.PersistentVolumeClaim {
	return &v1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "data-" + restoredPVName, UID: uid}}
}

func backupOf(t *testing.T, date string, pv *v1.PersistentVolume) *v1alpha1.CephMetadataBackup {
	t.Helper()
	backup := pendingBackup(t, date+"-persistentvolume-"+pv.Name, pv)
	backup.Labels[BackupDateLabelKey] = date
	return backup
}

// newPVClient gives every created PV a UID and honours the preconditions of a
// deletion, which the fake client does not.
func newPVClient(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	interval := PVDeletionPollInterval
	PVDeletionPollInterval = time.Millisecond
	t.Cleanup(func() { PVDeletionPollInterval = interval })
	created := 0
	return fake.NewClientBuilder().WithScheme(migrateScheme(t)).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if pv, ok := obj.(*v1.PersistentVolume); ok {
				created++
				pv.UID = types.UID(fmt.Sprintf("created-%d", created))
			}
			return cl.Create(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			options := client.DeleteOptions{}
			options.ApplyOptions(opts)
			if pv, ok := obj.(*v1.PersistentVolume); ok && options.Preconditions != nil && options.Preconditions.UID != nil {
				current := &v1.PersistentVolume{}
				if err := cl.Get(ctx, client.ObjectKeyFromObject(pv), current); err != nil {
					return err
				}
				version := options.Preconditions.ResourceVersion
				if current.UID != *options.Preconditions.UID || version != nil && *version != current.ResourceVersion {
					return apierrors.NewConflict(schema.GroupResource{Resource: "persistentvolumes"}, pv.Name, fmt.Errorf("the precondition does not match"))
				}
			}
			return cl.Delete(ctx, obj, opts...)
		},
	}).Build()
}

// terminate leaves the PV the way the API server keeps a deleted PV that has a
// finalizer.
func terminate(t *testing.T, cl client.Client) {
	t.Helper()
	pv := getMigratePV(t, cl, restoredPVName)
	pv.Finalizers = []string{pvProtection}
	if err := cl.Update(t.Context(), pv); err != nil {
		t.Fatal(err)
	}
	if err := cl.Delete(t.Context(), pv); err != nil {
		t.Fatal(err)
	}
	if getMigratePV(t, cl, restoredPVName).DeletionTimestamp == nil {
		t.Fatal("the PV is not terminating")
	}
}

// replacePV puts another object in the place of the PV.
func replacePV(ctx context.Context, cl client.Client, replacement *v1.PersistentVolume) error {
	pv := &v1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: replacement.Name}}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(pv), pv); err == nil {
		if len(pv.Finalizers) != 0 {
			pv.Finalizers = nil
			if err := cl.Update(ctx, pv); err != nil {
				return err
			}
		}
		if err := cl.Delete(ctx, pv); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return cl.Create(ctx, replacement.DeepCopy())
}

func requirePV(t *testing.T, cl client.Client, want v1.PersistentVolumeReclaimPolicy) *v1.PersistentVolume {
	t.Helper()
	pv, original := getMigratePV(t, cl, restoredPVName), interruptedPV()
	if pv.DeletionTimestamp != nil {
		t.Fatal("the PV is being deleted")
	}
	if pv.Spec.CSI.VolumeHandle != original.Spec.CSI.VolumeHandle || pv.Spec.ClaimRef == nil || pv.Spec.ClaimRef.Name != original.Spec.ClaimRef.Name {
		t.Fatalf("the PV is the volume %s of the claim %v", pv.Spec.CSI.VolumeHandle, pv.Spec.ClaimRef)
	}
	if got := pv.Spec.PersistentVolumeReclaimPolicy; got != want {
		t.Errorf("the reclaim policy is %s, want %s", got, want)
	}
	if mark, present := pv.Annotations[PVAnnotationOriginalReclaimPolicy]; present && pv.UID != "left-uid" {
		t.Errorf("a new PV has the annotation of the migration: %s", mark)
	}
	return pv
}

// output returns what run prints.
func output(t *testing.T, run func()) string {
	t.Helper()
	stdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	printed := make(chan string)
	go func() { raw, _ := io.ReadAll(r); printed <- string(raw) }()
	os.Stdout = w
	func() {
		defer func() { os.Stdout = stdout; _ = w.Close() }()
		run()
	}()
	return <-printed
}

func warnsAboutPV(printed string) bool {
	for line := range strings.Lines(printed) {
		if strings.Contains(line, "WARNING") && strings.Contains(line, restoredPVName) {
			return true
		}
	}
	return false
}

func TestRestoreReclaimPolicy(t *testing.T) {
	newSecret := func(pv *v1.PersistentVolume) {
		ref := v1.SecretReference{Namespace: ModuleNamespace, Name: migrateNewSecret}
		pv.Spec.CSI.NodeStageSecretRef, pv.Spec.CSI.ControllerExpandSecretRef = &ref, &ref
	}
	noClaimUID := func(pv *v1.PersistentVolume) { pv.Spec.ClaimRef.UID = "" }
	for _, tt := range []struct {
		name string
		// left is the PV in the cluster, nil when it is missing.
		left        *v1.PersistentVolume
		terminating bool
		claim       types.UID
		want        v1.PersistentVolumeReclaimPolicy
		warning     bool
	}{
		{name: "live, not changed yet", left: leftPV(), claim: "claim-uid", want: deletePolicy},
		{name: "live, already migrated", left: leftPV(newSecret), claim: "claim-uid", want: deletePolicy},
		{name: "live, marked", left: leftPV(marked("left-uid")), claim: "claim-uid", want: deletePolicy},
		{name: "live, Retain without the mark", left: leftPV(withRetain), claim: "claim-uid", want: retainPolicy, warning: true},
		{name: "live, mark of another PV", left: leftPV(marked("other-uid")), claim: "claim-uid", want: retainPolicy, warning: true},
		{name: "live, unreadable mark", left: leftPV(marked("left-uid"), func(pv *v1.PersistentVolume) {
			pv.Annotations[PVAnnotationOriginalReclaimPolicy] = "Delete"
		}), claim: "claim-uid", want: retainPolicy, warning: true},
		{name: "live, marked, claim gone", left: leftPV(marked("left-uid")), want: retainPolicy, warning: true},
		{name: "live, marked, claim created anew", left: leftPV(marked("left-uid")), claim: "new-uid", want: retainPolicy, warning: true},
		{name: "terminating, marked", left: leftPV(marked("left-uid")), terminating: true, claim: "claim-uid", want: deletePolicy},
		{name: "terminating, Retain without the mark", left: leftPV(withRetain), terminating: true, claim: "claim-uid", want: retainPolicy, warning: true},
		{name: "terminating, not changed yet", left: leftPV(), terminating: true, claim: "claim-uid", want: deletePolicy},
		{name: "terminating, marked, claim gone", left: leftPV(marked("left-uid")), terminating: true, want: retainPolicy, warning: true},
		{name: "missing", claim: "claim-uid", want: deletePolicy},
		{name: "missing, claim gone", want: retainPolicy, warning: true},
		{name: "missing, claim created anew", claim: "new-uid", want: retainPolicy, warning: true},
		{name: "live, restored by hand without the claim UID", left: leftPV(noClaimUID, withRetain), claim: "claim-uid", want: retainPolicy, warning: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			backup := backupOf(t, testBackupDate, interruptedPV())
			objects := []client.Object{backup}
			if tt.left != nil {
				objects = append(objects, tt.left)
			}
			if tt.claim != "" {
				objects = append(objects, claim(tt.claim))
			}
			cl := newPVClient(t, objects...)
			if tt.terminating {
				terminate(t, cl)
			}
			printed := output(t, func() {
				if err := restorePending(t.Context(), cl); err != nil {
					t.Fatal(err)
				}
			})
			pv := requirePV(t, cl, tt.want)
			if tt.left != nil && !tt.terminating && pv.UID != "left-uid" {
				t.Error("a live PV was replaced")
			}
			if _, valid := markedReclaimPolicy(pv); valid {
				t.Error("the mark is left after the decision")
			}
			if warnsAboutPV(printed) != tt.warning {
				t.Errorf("a warning with the name of the PV: %v, want %v", !tt.warning, tt.warning)
			}
			if got := recreatedLabel(t, cl, backup.Name); got != LabelValueTrue {
				t.Errorf("backup label %q, want %q", got, LabelValueTrue)
			}
		})
	}
}

// The order of the list must not matter: the newest backup counts.
func TestSeveralBackupsOfOnePV(t *testing.T) {
	const older, newer = "20250101-000000", "20250601-000000"
	otherSecret := func(pv *v1.PersistentVolume) { pv.Spec.CSI.NodeStageSecretRef.Name = "older" }
	for _, tt := range []struct {
		name         string
		older, newer *v1.PersistentVolume
		want         v1.PersistentVolumeReclaimPolicy
	}{
		{"the same policy", interruptedPV(otherSecret), interruptedPV(), deletePolicy},
		{"Retain is newer", interruptedPV(otherSecret), interruptedPV(withRetain), retainPolicy},
		{"Retain is older", interruptedPV(otherSecret, withRetain), interruptedPV(), retainPolicy},
		{"different volumes", interruptedPV(otherSecret, otherHandle, withRetain), interruptedPV(), deletePolicy},
	} {
		for _, reversed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reversed=%v", tt.name, reversed), func(t *testing.T) {
				backups := []*v1alpha1.CephMetadataBackup{backupOf(t, older, tt.older), backupOf(t, newer, tt.newer)}
				base := newPVClient(t, backups[0], backups[1], claim("claim-uid"))
				cl := interceptor.NewClient(base, interceptor.Funcs{
					List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						err := cl.List(ctx, list, opts...)
						if l, ok := list.(*v1alpha1.CephMetadataBackupList); ok && reversed && len(l.Items) == 2 {
							l.Items[0], l.Items[1] = l.Items[1], l.Items[0]
						}
						return err
					},
				})
				if err := restorePending(t.Context(), cl); err != nil {
					t.Fatal(err)
				}
				if pv := requirePV(t, cl, tt.want); pv.Spec.CSI.NodeStageSecretRef.Name != migrateOldSecret {
					t.Errorf("the PV was created from the older backup")
				}
				olderLabel := LabelValueTrue
				if tt.name == "different volumes" {
					olderLabel = LabelValueFalse
				}
				for i, want := range []string{olderLabel, LabelValueTrue} {
					if got := recreatedLabel(t, cl, backups[i].Name); got != want {
						t.Errorf("label of %s is %q, want %q", backups[i].Name, got, want)
					}
				}
			})
		}
	}
}

var otherVolumes = map[string]pvChange{
	"another volume":    otherHandle,
	"another driver":    func(pv *v1.PersistentVolume) { pv.Spec.CSI.Driver = "cephfs.csi.ceph.com" },
	"another namespace": func(pv *v1.PersistentVolume) { pv.Spec.ClaimRef.Namespace = "other" },
	"another claim":     func(pv *v1.PersistentVolume) { pv.Spec.ClaimRef.Name = "other" },
	"another claim UID": func(pv *v1.PersistentVolume) { pv.Spec.ClaimRef.UID = "other" },
	"no claim":          func(pv *v1.PersistentVolume) { pv.Spec.ClaimRef = nil },
	"a foreign secret":  func(pv *v1.PersistentVolume) { pv.Spec.CSI.NodeStageSecretRef.Namespace = "app" },
	"no expand secret":  func(pv *v1.PersistentVolume) { pv.Spec.CSI.ControllerExpandSecretRef = nil },
	"not a Ceph volume": func(pv *v1.PersistentVolume) {
		pv.Spec.CSI = nil
		pv.Spec.HostPath = &v1.HostPathVolumeSource{Path: "/srv"}
	},
}

// Another volume under the name is left to the administrator, and the other PVs
// are restored nevertheless.
func TestRestoreLeavesAnotherVolume(t *testing.T) {
	second := migratePV("pvc-b", "d8-ceph-csi", migrateOldSecret)
	for name, change := range otherVolumes {
		for _, terminating := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/terminating=%v", name, terminating), func(t *testing.T) {
				backup := backupOf(t, testBackupDate, interruptedPV())
				cl := newPVClient(t, backup, backupOf(t, testBackupDate, second), leftPV(marked("left-uid"), change), claim("claim-uid"))
				if terminating {
					terminate(t, cl)
				}
				before := getMigratePV(t, cl, restoredPVName)
				printed := output(t, func() {
					if err := restorePending(t.Context(), cl); err != nil {
						t.Errorf("the module is blocked: %v", err)
					}
				})
				if after := getMigratePV(t, cl, restoredPVName); !reflect.DeepEqual(before, after) {
					t.Errorf("the PV changed: %+v", after)
				}
				if got := recreatedLabel(t, cl, backup.Name); got != LabelValueFalse {
					t.Errorf("backup label %q, want %q", got, LabelValueFalse)
				}
				if !warnsAboutPV(printed) {
					t.Error("no warning with the name of the PV")
				}
				if !pvExists(t, cl, "pvc-b") {
					t.Error("the other PV is not restored")
				}
			})
		}
	}
}

// The PV was created by someone else between the deletion and the creation.
func TestMigrationLeavesAnotherVolume(t *testing.T) {
	for name, change := range otherVolumes {
		t.Run(name, func(t *testing.T) {
			competitor := migratePV(restoredPVName, ModuleNamespace, migrateNewSecret)
			competitor.Spec.ClaimRef.UID = "claim-uid"
			competitor.Spec.PersistentVolumeReclaimPolicy = retainPolicy
			change(competitor)
			cl := newMigrateClient(t, restoredPVName, competitor, interruptedPV())
			if err := cl.Create(t.Context(), claim("claim-uid")); err != nil {
				t.Fatal(err)
			}
			if err := migrateListed(t, cl, interruptedPV()); err == nil {
				t.Error("no error")
			}
			if got := getMigratePV(t, cl, restoredPVName); !reflect.DeepEqual(got.Spec, competitor.Spec) {
				t.Errorf("the PV changed: %+v", got.Spec)
			}
			if got := backupRecreatedLabel(t, cl, restoredPVName); got != LabelValueFalse {
				t.Errorf("backup label %q, want %q", got, LabelValueFalse)
			}
		})
	}
}

func migrateListed(t *testing.T, cl client.Client, listed ...*v1.PersistentVolume) error {
	t.Helper()
	return MigratePVsToNewSecret(t.Context(), cl, migratePVList(listed...), migrateBackupTime, migrateSC, migrateNewSecret, migrateSource, "test")
}

// once runs change before the first call of the kind on the PV.
func once(cl client.WithWatch, verb string, change func(ctx context.Context, cl client.WithWatch) error) (client.Client, *bool) {
	done := new(bool)
	before := func(ctx context.Context, cl client.WithWatch, obj client.Object, current string) error {
		if _, ok := obj.(*v1.PersistentVolume); !ok || *done || current != verb {
			return nil
		}
		*done = true
		return change(ctx, cl)
	}
	return interceptor.NewClient(cl, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := before(ctx, cl, obj, "get"); err != nil {
				return err
			}
			return cl.Get(ctx, key, obj, opts...)
		},
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := before(ctx, cl, obj, "create"); err != nil {
				return err
			}
			return cl.Create(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := before(ctx, cl, obj, "patch"); err != nil {
				return err
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if err := before(ctx, cl, obj, "update"); err != nil {
				return err
			}
			return cl.Update(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if err := before(ctx, cl, obj, "delete"); err != nil {
				return err
			}
			return cl.Delete(ctx, obj, opts...)
		},
	}), done
}

// replacedDuringMigration: get is between the list and the first read, patch
// between the read and the PATCH, delete between the PATCH and the DELETE.
func replacedDuringMigration(t *testing.T, cluster func(t *testing.T) client.WithWatch) {
	for _, verb := range []string{"get", "patch", "delete"} {
		t.Run("another volume before "+verb, func(t *testing.T) {
			base := cluster(t)
			listed := getMigratePV(t, base, restoredPVName)
			other := interruptedPV(otherHandle)
			cl, done := once(base, verb, func(ctx context.Context, cl client.WithWatch) error { return replacePV(ctx, cl, other) })
			if err := migrateListed(t, cl, listed); err == nil {
				t.Error("no error")
			}
			if !*done {
				t.Fatal("the PV was not replaced, the test proves nothing")
			}
			got := getMigratePV(t, base, restoredPVName)
			if got.DeletionTimestamp != nil || got.Spec.CSI.VolumeHandle != "other" || got.Spec.PersistentVolumeReclaimPolicy != deletePolicy || got.Annotations[PVAnnotationOriginalReclaimPolicy] != "" {
				t.Errorf("the other volume changed: %+v", got)
			}
		})
		t.Run("the same volume with Retain before "+verb, func(t *testing.T) {
			base := cluster(t)
			listed := getMigratePV(t, base, restoredPVName)
			cl, done := once(base, verb, func(ctx context.Context, cl client.WithWatch) error {
				return replacePV(ctx, cl, interruptedPV(withRetain))
			})
			if err := migrateListed(t, cl, listed); err != nil {
				t.Fatal(err)
			}
			if pv := requirePV(t, base, retainPolicy); !*done || !referencesNewSecret(pv) {
				t.Errorf("replaced %v, the PV uses %v", *done, pv.Spec.CSI.NodeStageSecretRef)
			}
		})
	}
	t.Run("Retain set by an administrator before patch", func(t *testing.T) {
		base := cluster(t)
		cl, done := once(base, "patch", func(ctx context.Context, cl client.WithWatch) error {
			pv := &v1.PersistentVolume{}
			if err := cl.Get(ctx, types.NamespacedName{Name: restoredPVName}, pv); err != nil {
				return err
			}
			pv.Spec.PersistentVolumeReclaimPolicy = retainPolicy
			return cl.Update(ctx, pv)
		})
		if err := migrateListed(t, cl, getMigratePV(t, base, restoredPVName)); err != nil {
			t.Fatal(err)
		}
		if pv := requirePV(t, base, retainPolicy); !*done || !referencesNewSecret(pv) {
			t.Error("the PV is not migrated")
		}
		if data := backedUp(t, base); data.Spec.PersistentVolumeReclaimPolicy != retainPolicy {
			t.Error("the backup has the policy from before the change")
		}
	})
}

func backedUp(t *testing.T, cl client.Client) *v1.PersistentVolume {
	t.Helper()
	backup := &v1alpha1.CephMetadataBackup{}
	name := migrateBackupTime.Format("20060102-150405") + "-persistentvolume-" + restoredPVName
	if err := cl.Get(t.Context(), types.NamespacedName{Name: name}, backup); err != nil {
		t.Fatal(err)
	}
	pv, err := backedUpPV(backup)
	if err != nil {
		t.Fatal(err)
	}
	return pv
}

func TestPVReplacedDuringMigration(t *testing.T) {
	replacedDuringMigration(t, func(t *testing.T) client.WithWatch {
		return newPVClient(t, leftPV(), claim("claim-uid"))
	})
}

// The fake client does not check a UID. The API server does.
func TestPVReplacedDuringMigrationOnAPIServer(t *testing.T) {
	env, err := crdtest.Start(crdtest.Options{
		CRDPaths: []string{"../../../crds"}, AddToScheme: []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, v1alpha1.AddToScheme},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	interval := PVDeletionPollInterval
	PVDeletionPollInterval = 50 * time.Millisecond
	t.Cleanup(func() { PVDeletionPollInterval = interval })
	cl, err := client.NewWithWatch(env.Config, client.Options{Scheme: migrateScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	replacedDuringMigration(t, func(t *testing.T) client.WithWatch {
		ctx := t.Context()
		if err := cl.DeleteAllOf(ctx, &v1alpha1.CephMetadataBackup{}); err != nil {
			t.Fatal(err)
		}
		// Without a claim UID no claim is needed.
		if err := replacePV(ctx, cl, interruptedPV(func(pv *v1.PersistentVolume) { pv.Spec.ClaimRef.UID = "" })); err != nil {
			t.Fatal(err)
		}
		return cl
	})

	pvc := claim("")
	pvc.Spec = v1.PersistentVolumeClaimSpec{
		AccessModes: []v1.PersistentVolumeAccessMode{v1.ReadWriteOnce},
		Resources:   v1.VolumeResourceRequirements{Requests: v1.ResourceList{v1.ResourceStorage: resource.MustParse("1Gi")}},
	}
	for _, obj := range []client.Object{&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: pvc.Namespace}}, pvc} {
		if err := cl.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	changedDuringMigration(t, func(t *testing.T) client.WithWatch {
		if err := cl.DeleteAllOf(t.Context(), &v1alpha1.CephMetadataBackup{}); err != nil {
			t.Fatal(err)
		}
		err := replacePV(t.Context(), cl, interruptedPV(func(pv *v1.PersistentVolume) {
			pv.Spec.ClaimRef.UID, pv.Finalizers = pvc.UID, []string{pvProtection}
		}))
		if err != nil {
			t.Fatal(err)
		}
		return cl
	})
	t.Run("the PV itself is migrated", func(t *testing.T) {
		if err := cl.DeleteAllOf(t.Context(), &v1alpha1.CephMetadataBackup{}); err != nil {
			t.Fatal(err)
		}
		if err := replacePV(t.Context(), cl, interruptedPV(func(pv *v1.PersistentVolume) { pv.Spec.ClaimRef.UID = pvc.UID })); err != nil {
			t.Fatal(err)
		}
		if err := migrateListed(t, cl, getMigratePV(t, cl, restoredPVName)); err != nil {
			t.Fatal(err)
		}
		if pv := requirePV(t, cl, deletePolicy); !referencesNewSecret(pv) {
			t.Error("the PV is not migrated")
		}
	})
}

// changedDuringMigration: somebody updates the PV itself, not another object. The
// claim exists, so only this update decides between Delete and Retain.
func changedDuringMigration(t *testing.T, cluster func(t *testing.T) client.WithWatch) {
	keepRetain := func(pv *v1.PersistentVolume) { delete(pv.Annotations, PVAnnotationOriginalReclaimPolicy) }
	updates := 0
	harmless := func(pv *v1.PersistentVolume) {
		updates++
		pv.Annotations["controller"] = fmt.Sprint(updates)
	}
	const always = 1 << 30
	for _, tt := range []struct {
		name string
		// terminating: before the finalizers are removed, otherwise before the DELETE.
		terminating bool
		change      pvChange
		times       int
		want        v1.PersistentVolumeReclaimPolicy
	}{
		{"annotation removed before delete", false, keepRetain, 1, retainPolicy},
		{"annotation removed while terminating", true, keepRetain, 1, retainPolicy},
		// Without finalizers the DELETE is the end of the PV.
		{"annotation removed before delete, no finalizers", false, keepRetain, 1, retainPolicy},
		{"annotation and finalizers removed while terminating", true, func(pv *v1.PersistentVolume) {
			keepRetain(pv)
			pv.Finalizers = nil
		}, 1, retainPolicy},
		{"harmless updates before delete", false, harmless, 4, deletePolicy},
		{"harmless updates while terminating", true, harmless, 4, deletePolicy},
		{"annotation removed after harmless updates", true, func(pv *v1.PersistentVolume) {
			if harmless(pv); updates == 3 {
				keepRetain(pv)
			}
		}, 3, retainPolicy},
		{"endless updates before delete", false, harmless, always, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := cluster(t)
			listed := getMigratePV(t, base, restoredPVName)
			if strings.HasSuffix(tt.name, "no finalizers") {
				listed.Finalizers = nil
				if err := base.Update(t.Context(), listed); err != nil {
					t.Fatal(err)
				}
			}
			changes := 0
			updates = 0
			change := func(ctx context.Context, cl client.WithWatch, obj client.Object, deletion bool) error {
				if _, ok := obj.(*v1.PersistentVolume); !ok || changes >= tt.times || deletion == tt.terminating {
					return nil
				}
				pv := &v1.PersistentVolume{}
				if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), pv); err != nil {
					return client.IgnoreNotFound(err)
				}
				if tt.terminating && pv.DeletionTimestamp == nil {
					return nil
				}
				changes++
				tt.change(pv)
				return cl.Update(ctx, pv)
			}
			cl := interceptor.NewClient(base, interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if err := change(ctx, cl, obj, false); err != nil {
						return err
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if err := change(ctx, cl, obj, true); err != nil {
						return err
					}
					return cl.Delete(ctx, obj, opts...)
				},
			})
			err := migrateListed(t, cl, listed)
			if tt.times == always {
				pv := getMigratePV(t, base, restoredPVName)
				if err == nil || changes != pvAttempts || pv.UID != listed.UID || pv.DeletionTimestamp != nil || pv.Spec.PersistentVolumeReclaimPolicy != retainPolicy {
					t.Fatalf("error %v after %d changes, the PV %+v", err, changes, pv)
				}
				// The next run finds it quiet.
				if err := migrateListed(t, base, pv); err != nil {
					t.Fatal(err)
				}
				requirePV(t, base, deletePolicy)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if changes != tt.times {
				t.Fatalf("%d changes, want %d, the test proves nothing", changes, tt.times)
			}
			if pv := requirePV(t, base, tt.want); !referencesNewSecret(pv) || pv.UID == listed.UID {
				t.Error("the PV is not migrated")
			}
			if got := backedUp(t, base).Spec.PersistentVolumeReclaimPolicy; got != tt.want {
				t.Errorf("the backup has %s, want %s", got, tt.want)
			}
		})
	}
}

func TestPVChangedDuringMigration(t *testing.T) {
	changedDuringMigration(t, func(t *testing.T) client.WithWatch {
		return newPVClient(t, leftPV(func(pv *v1.PersistentVolume) { pv.Finalizers = []string{pvProtection} }), claim("claim-uid"))
	})
}

func TestPVChangedDuringRestore(t *testing.T) {
	setRetain := func(ctx context.Context, cl client.WithWatch) error {
		pv := &v1.PersistentVolume{}
		if err := cl.Get(ctx, types.NamespacedName{Name: restoredPVName}, pv); err != nil {
			return err
		}
		delete(pv.Annotations, PVAnnotationOriginalReclaimPolicy)
		return cl.Update(ctx, pv)
	}
	for _, terminating := range []bool{false, true} {
		t.Run(fmt.Sprintf("the administrator keeps Retain, terminating=%v", terminating), func(t *testing.T) {
			base := newPVClient(t, backupOf(t, testBackupDate, interruptedPV()), leftPV(marked("left-uid")), claim("claim-uid"))
			if terminating {
				terminate(t, base)
			}
			cl, _ := once(base, "patch", setRetain)
			if err := restorePending(t.Context(), cl); err != nil {
				t.Fatal(err)
			}
			requirePV(t, base, retainPolicy)
		})
		t.Run(fmt.Sprintf("another volume takes the name, terminating=%v", terminating), func(t *testing.T) {
			base := newPVClient(t, backupOf(t, testBackupDate, interruptedPV()), leftPV(marked("left-uid")), claim("claim-uid"))
			if terminating {
				terminate(t, base)
			}
			cl, _ := once(base, "patch", func(ctx context.Context, cl client.WithWatch) error {
				return replacePV(ctx, cl, interruptedPV(otherHandle))
			})
			if err := restorePending(t.Context(), cl); err != nil {
				t.Fatal(err)
			}
			got := getMigratePV(t, base, restoredPVName)
			if got.Spec.CSI.VolumeHandle != "other" || got.DeletionTimestamp != nil || got.Spec.PersistentVolumeReclaimPolicy != deletePolicy {
				t.Errorf("the other volume changed: %+v", got)
			}
		})
	}
	t.Run("gone before the patch", func(t *testing.T) {
		base := newPVClient(t, backupOf(t, testBackupDate, interruptedPV()), leftPV(marked("left-uid")), claim("claim-uid"))
		cl, _ := once(base, "patch", func(ctx context.Context, cl client.WithWatch) error {
			return cl.Delete(ctx, leftPV())
		})
		if err := restorePending(t.Context(), cl); err != nil {
			t.Fatal(err)
		}
		requirePV(t, base, deletePolicy)
	})
	t.Run("created before the create", func(t *testing.T) {
		base := newPVClient(t, backupOf(t, testBackupDate, interruptedPV()), claim("claim-uid"))
		cl, _ := once(base, "create", func(ctx context.Context, cl client.WithWatch) error {
			return cl.Create(ctx, leftPV(withRetain))
		})
		if err := restorePending(t.Context(), cl); err != nil {
			t.Fatal(err)
		}
		requirePV(t, base, retainPolicy)
	})
}

func TestRestoredPVThatVanishesStaysPending(t *testing.T) {
	backup := backupOf(t, testBackupDate, interruptedPV())
	cl := newPVClient(t, backup, claim("claim-uid"))
	restores, err := PendingPVRestores(t.Context(), cl, testBackupSource, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := CompleteRestoredPVs(t.Context(), cl, &v1.PersistentVolumeList{}, restores, "test"); err == nil {
		t.Error("a vanished PV is reported as restored")
	}
	if got := recreatedLabel(t, cl, backup.Name); got != LabelValueFalse {
		t.Fatalf("backup label %q, want %q", got, LabelValueFalse)
	}
	if err := restorePending(t.Context(), cl); err != nil {
		t.Fatal(err)
	}
	// Whoever has deleted it may have changed the policy before.
	requirePV(t, cl, retainPolicy)
}

// The policy and its record go in one write, and only the old object has the record.
func TestRetainIsWrittenWithTheMark(t *testing.T) {
	cluster := newPVClient(t, leftPV(), claim("claim-uid"))
	retained := 0
	cl := interceptor.NewClient(cluster, interceptor.Funcs{
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			raw, err := patch.Data(obj)
			if err != nil {
				return err
			}
			var body v1.PersistentVolume
			if err := json.Unmarshal(raw, &body); err != nil {
				return err
			}
			if body.UID == "" || body.ResourceVersion == "" {
				t.Errorf("a PATCH without the identity of the object: %s", raw)
			}
			if body.Spec.PersistentVolumeReclaimPolicy == retainPolicy {
				retained++
				body.Spec.PersistentVolumeReclaimPolicy = retainPolicy
				if policy, valid := markedReclaimPolicy(&body); !valid || policy != deletePolicy {
					t.Errorf("Retain without a valid mark: %s", raw)
				}
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
	})
	if err := migrateListed(t, cl, leftPV()); err != nil {
		t.Fatal(err)
	}
	if retained != 1 {
		t.Errorf("%d patches with Retain, want 1", retained)
	}
	requirePV(t, cluster, deletePolicy)
	if original := backedUp(t, cluster); original.Annotations[PVAnnotationOriginalReclaimPolicy] != "" || original.Spec.PersistentVolumeReclaimPolicy != deletePolicy {
		t.Errorf("the backup is not the PV from before the migration: %+v", original)
	}
}

func TestMigrationOfPVWithoutItsClaim(t *testing.T) {
	released := func(pv *v1.PersistentVolume) { pv.Status.Phase = v1.VolumeReleased }
	bound := func(pv *v1.PersistentVolume) { pv.Status.Phase = v1.VolumeBound }
	for _, tt := range []struct {
		name   string
		listed *v1.PersistentVolume
		want   v1.PersistentVolumeReclaimPolicy
	}{
		{"released before the migration", leftPV(released), retainPolicy},
		{"claim deleted during the migration", leftPV(bound), retainPolicy},
		{"marked by an interrupted run, claim deleted since", leftPV(marked("left-uid"), bound), retainPolicy},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cl := newPVClient(t, tt.listed)
			if err := migrateListed(t, cl, tt.listed); err != nil {
				t.Fatal(err)
			}
			requirePV(t, cl, tt.want)
		})
	}
}

func TestMigrationOfPVBeingDeleted(t *testing.T) {
	for name, vanished := range map[string]bool{"terminating": false, "gone since the list": true} {
		t.Run(name, func(t *testing.T) {
			cl := newPVClient(t, leftPV(), claim("claim-uid"))
			terminate(t, cl)
			listed := getMigratePV(t, cl, restoredPVName)
			if vanished {
				pv := listed.DeepCopy()
				pv.Finalizers = nil
				if err := cl.Update(t.Context(), pv); err != nil {
					t.Fatal(err)
				}
				if pvExists(t, cl, restoredPVName) {
					t.Fatal("the PV is still there")
				}
			}
			if err := migrateListed(t, cl, listed); err != nil {
				t.Fatal(err)
			}
			want := deletePolicy
			if vanished {
				// Whoever has deleted it may have changed the policy before.
				want = retainPolicy
			}
			if pv := requirePV(t, cl, want); !referencesNewSecret(pv) {
				t.Errorf("the PV uses %v", pv.Spec.CSI.NodeStageSecretRef)
			}
		})
	}
}

func TestDeletionSecretOfMigratedPV(t *testing.T) {
	for name, annotations := range map[string]map[string]string{
		"no annotations":    nil,
		"other annotations": {"a": "b"},
		"old secret": {
			PVAnnotationProvisionerDeletionSecretNamespace: "d8-ceph-csi", PVAnnotationProvisionerDeletionSecretName: migrateOldSecret,
		},
	} {
		for _, changed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/changed=%v", name, changed), func(t *testing.T) {
				listed := migratePV(restoredPVName, ModuleNamespace, migrateNewSecret)
				listed.UID, listed.Annotations = "left-uid", annotations
				base := newPVClient(t, listed.DeepCopy())
				cl := client.Client(base)
				if changed {
					cl, _ = once(base, "update", func(ctx context.Context, cl client.WithWatch) error {
						pv := &v1.PersistentVolume{}
						if err := cl.Get(ctx, client.ObjectKeyFromObject(listed), pv); err != nil {
							return err
						}
						pv.Labels = map[string]string{"changed": "meanwhile"}
						return cl.Update(ctx, pv)
					})
				}
				if err := migrateListed(t, cl, listed); err != nil {
					t.Fatal(err)
				}
				pv := getMigratePV(t, base, restoredPVName)
				if pv.UID != "left-uid" || !referencesNewSecret(pv) {
					t.Errorf("UID %s, annotations %v", pv.UID, pv.Annotations)
				}
				if annotations["a"] != pv.Annotations["a"] || changed != (pv.Labels["changed"] != "") {
					t.Errorf("a change of somebody else is lost: %v %v", pv.Annotations, pv.Labels)
				}
			})
		}
	}
}

// An administrator sets Retain on a Released PV and deletes it to keep the image,
// after the hook has listed it.
func TestReleasedPVThatVanishesIsNotCreatedAnew(t *testing.T) {
	for _, verb := range []string{"get", "patch", "delete"} {
		t.Run("before "+verb, func(t *testing.T) {
			listed := leftPV(func(pv *v1.PersistentVolume) { pv.Status.Phase = v1.VolumeReleased })
			base := newPVClient(t, listed)
			cl, done := once(base, verb, func(ctx context.Context, cl client.WithWatch) error {
				return cl.Delete(ctx, listed.DeepCopy())
			})
			printed := output(t, func() {
				if err := migrateListed(t, cl, listed); err != nil {
					t.Fatal(err)
				}
			})
			if !*done || !warnsAboutPV(printed) {
				t.Errorf("deleted %v, no warning with the name of the PV", *done)
			}
			if pvExists(t, base, restoredPVName) {
				t.Error("the PV is back")
			}
			restores, err := PendingPVRestores(t.Context(), base, migrateSource, "test")
			if err != nil || len(restores) != 0 {
				t.Errorf("a later run would restore %v, error %v", restores, err)
			}
		})
	}
}

// An older release has created the PV anew with Delete after its claim was lost.
func TestReleasedPVOfAnOlderReleaseGetsRetain(t *testing.T) {
	left := leftPV(func(pv *v1.PersistentVolume) { pv.Status.Phase = v1.VolumeReleased })
	cl := newPVClient(t, left, backupOf(t, testBackupDate, interruptedPV()), claim("new-uid"))
	if err := restorePending(t.Context(), cl); err != nil {
		t.Fatal(err)
	}
	requirePV(t, cl, retainPolicy)
}

// Only some of the backups are completed. Whichever of them has Retain, the PV must
// not have Delete after this run or the next one, which may find it gone.
func TestPartlyCompletedBackupsKeepRetain(t *testing.T) {
	const older, newer = "20250101-000000", "20250601-000000"
	for i := range 16 {
		retained, refused := []string{older, newer}[i&1], []string{older, newer}[i>>1&1]
		live, vanishes := i&4 != 0, i&8 != 0
		t.Run(fmt.Sprintf("Retain in %s, %s is refused, live=%v, vanishes=%v", retained, refused, live, vanishes), func(t *testing.T) {
			objects := []client.Object{claim("claim-uid")}
			if live {
				objects = append(objects, leftPV())
			}
			for _, date := range []string{older, newer} {
				pv := interruptedPV()
				if date == retained {
					withRetain(pv)
				}
				objects = append(objects, backupOf(t, date, pv))
			}
			base := newPVClient(t, objects...)
			refusals := 0
			refuse := func(obj client.Object) error {
				if _, ok := obj.(*v1alpha1.CephMetadataBackup); ok && strings.HasPrefix(obj.GetName(), refused) {
					refusals++
					return apierrors.NewForbidden(schema.GroupResource{Resource: "cephmetadatabackups"}, obj.GetName(), fmt.Errorf("test"))
				}
				return nil
			}
			cl := interceptor.NewClient(base, interceptor.Funcs{
				Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if err := refuse(obj); err != nil {
						return err
					}
					return cl.Update(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if err := refuse(obj); err != nil {
						return err
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			})
			if err := restorePending(t.Context(), cl); err == nil || refusals == 0 {
				t.Fatalf("%d refusals, error %v, the test proves nothing", refusals, err)
			}
			pv := requirePV(t, base, retainPolicy)
			if vanishes {
				if err := base.Delete(t.Context(), pv); err != nil {
					t.Fatal(err)
				}
			}
			if err := restorePending(t.Context(), base); err != nil {
				t.Fatal(err)
			}
			requirePV(t, base, retainPolicy)
		})
	}
}
