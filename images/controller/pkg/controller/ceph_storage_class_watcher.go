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
	"time"

	"github.com/google/go-cmp/cmp"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	v1alpha1 "github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/config"
	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/inuse"
	"github.com/deckhouse/sds-common-lib/logger"
	"github.com/deckhouse/sds-common-lib/storageclass"
)

const (
	CephStorageClassCtrlName = "d8-ceph-storage-class-controller"

	// StorageClassManagedByValue is the value of the managed-by label on the
	// StorageClasses the module creates: the name of the module.
	StorageClassManagedByValue = "csi-ceph"

	StorageClassKind       = "StorageClass"
	StorageClassAPIVersion = "storage.k8s.io/v1"

	CephStorageClassRBDProvisioner    = "rbd.csi.ceph.com"
	CephStorageClassCephFSProvisioner = "cephfs.csi.ceph.com"

	CephStorageClassControllerFinalizerName = "storage.deckhouse.io/ceph-storage-class-controller"

	// CephStorageClassManagedLabelKey/Value is the managed-by label that
	// releases before the shared engine wrote on the VolumeSnapshotClasses
	// they created. The key matches storageclass.ManagedByLabel; only the
	// value is legacy.
	CephStorageClassManagedLabelKey   = "storage.deckhouse.io/managed-by"
	CephStorageClassManagedLabelValue = "ceph-storage-class-controller"
)

// inUseRequeueInterval is used instead of cfg.RequeueStorageClassInterval when
// a pass was blocked by inuse.Error: the dependents it reports (PVs, PVCs,
// VolumeAttachments, VolumeSnapshotContents) change far less often than a
// StorageClass's own reconcile cadence calls for, so retrying immediately at
// the configured interval would mostly repeat the same expensive, paginated
// cluster-wide scan for nothing.
const inUseRequeueInterval = time.Minute

// requeueAfterForStorageClass picks the delay before retrying a StorageClass
// reconcile pass that asked for a requeue. inuse.Error gets the longer,
// fixed inUseRequeueInterval regardless of cfg; any other reason for a
// requeue keeps the module's configured interval.
func requeueAfterForStorageClass(cfg config.Options, err error) time.Duration {
	if inuse.IsInUse(err) {
		return inUseRequeueInterval
	}
	return cfg.RequeueStorageClassInterval * time.Second
}

func RunCephStorageClassWatcherController(
	mgr manager.Manager,
	cfg config.Options,
	log logger.Logger,
) (controller.Controller, error) {
	cl := mgr.GetClient()
	reader := mgr.GetAPIReader()
	recorder := mgr.GetEventRecorder(CephStorageClassCtrlName)

	reconcileLog := log.Named("reconcile")

	c, err := controller.New(CephStorageClassCtrlName, mgr, controller.Options{
		Reconciler: reconcile.Func(func(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
			log := reconcileLog

			log.Info(fmt.Sprintf("starts Reconcile for the CephStorageClass %q", request.Name))
			cephSC := &v1alpha1.CephStorageClass{}
			err := cl.Get(ctx, request.NamespacedName, cephSC)
			if err != nil && !k8serr.IsNotFound(err) {
				log.Error(fmt.Sprintf("unable to get CephStorageClass, name: %s", request.Name), logger.Err(err))
				return reconcile.Result{}, err
			}

			if cephSC.Name == "" {
				log.Info(fmt.Sprintf("seems like the CephStorageClass for the request %s was deleted. Reconcile retrying will stop.", request.Name))
				return reconcile.Result{}, nil
			}

			shouldRequeue, msg, err := RunStorageClassEventReconcile(ctx, cl, reader, log, cephSC, cfg.ControllerNamespace, cfg.StorageClassLabelIgnoredPrefixes)
			log.Info(fmt.Sprintf("CephStorageClass %s has been reconciled with message: %s", cephSC.Name, msg))
			if err != nil {
				log.Error(fmt.Sprintf("an error occurred while reconciles the CephStorageClass, name: %s", cephSC.Name), logger.Err(err))
			}

			// The status is written on every pass over a live object, not only
			// when the pass produced a message: a successful reconcile that had
			// nothing to say still has to publish Ready=True, or the condition
			// stays absent and is indistinguishable from never evaluated.
			//
			// A deletion pass that failed still writes: the finalizer is then
			// held, the object is alive, and its status is the only in-cluster
			// signal of what is blocking the teardown. Only the object itself
			// disappearing under the write is tolerated.
			if shouldPublishStatus(cephSC, err, shouldRequeue) {
				log.Debug(fmt.Sprintf("update the CephStorageClass %s status with message: %s", cephSC.Name, msg))
				upErr := updateCephStorageClassStatus(ctx, cl, recorder, cephSC, err, msg)
				switch {
				case k8serr.IsNotFound(upErr):
					log.Debug(fmt.Sprintf("the CephStorageClass %s is gone, its status was not written", cephSC.Name))
				case upErr != nil:
					log.Error(fmt.Sprintf("unable to update the CephStorageClass %s", cephSC.Name), logger.Err(upErr))
					shouldRequeue = true
				}
			}

			if shouldRequeue {
				log.Warn(fmt.Sprintf("reconciler will requeue the request, name: %s", request.Name))
				return reconcile.Result{RequeueAfter: requeueAfterForStorageClass(cfg, err)}, nil
			}

			log.Info(fmt.Sprintf("ends Reconcile for the CephStorageClass %q", request.Name))
			return reconcile.Result{}, nil
		}),
	})
	if err != nil {
		log.Error("unable to create controller", logger.Err(err))
		return nil, err
	}

	err = c.Watch(source.Kind(mgr.GetCache(), &v1alpha1.CephStorageClass{}, handler.TypedFuncs[*v1alpha1.CephStorageClass, reconcile.Request]{
		CreateFunc: func(_ context.Context, e event.TypedCreateEvent[*v1alpha1.CephStorageClass], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			log.Named("create").Info(fmt.Sprintf("get event for CephStorageClass %q. Add to the queue", e.Object.GetName()))
			request := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: e.Object.GetNamespace(), Name: e.Object.GetName()}}
			q.Add(request)
		},
		UpdateFunc: func(_ context.Context, e event.TypedUpdateEvent[*v1alpha1.CephStorageClass], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			log := log.Named("update")

			log.Debug(fmt.Sprintf("get event for CephStorageClass %q. Check if it should be reconciled", e.ObjectNew.GetName()))

			oldCephSC := e.ObjectOld
			newCephSC := e.ObjectNew

			if !shouldEnqueueCephStorageClassUpdate(oldCephSC, newCephSC) {
				log.Debug(fmt.Sprintf("an update event for the CephStorageClass %s changes nothing the StorageClass is built from. It will not be reconciled", newCephSC.Name))
				return
			}

			log.Info(fmt.Sprintf("the CephStorageClass %q will be reconciled. Add to the queue", newCephSC.Name))
			request := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: newCephSC.Namespace, Name: newCephSC.Name}}
			q.Add(request)
		},
	},
	),
	)
	if err != nil {
		log.Error("unable to watch the events", logger.Err(err))
		return nil, err
	}

	err = c.Watch(source.Kind(mgr.GetCache(), &v1alpha1.CephClusterConnection{}, cephClusterConnectionClassHandler(cl, log)))
	if err != nil {
		log.Error("unable to watch the CephClusterConnection events", logger.Err(err))
		return nil, err
	}

	return c, nil
}

// cephClusterConnectionClassHandler enqueues the CephStorageClasses of a
// CephClusterConnection that appears, goes away or changes its Ready
// condition, so that WaitingForDependency of a class follows its connection.
func cephClusterConnectionClassHandler(cl client.Client, log logger.Logger) handler.TypedEventHandler[*v1alpha1.CephClusterConnection, reconcile.Request] {
	enqueueClassesOf := func(ctx context.Context, cc *v1alpha1.CephClusterConnection, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		classes := &v1alpha1.CephStorageClassList{}
		if err := cl.List(ctx, classes); err != nil {
			log.Error(fmt.Sprintf("unable to list CephStorageClasses for the CephClusterConnection %q", cc.Name), logger.Err(err))
			return
		}
		for _, sc := range classes.Items {
			if sc.Spec.ConnectionName() == cc.Name {
				q.Add(reconcile.Request{NamespacedName: types.NamespacedName{Name: sc.Name}})
			}
		}
	}

	return handler.TypedFuncs[*v1alpha1.CephClusterConnection, reconcile.Request]{
		CreateFunc: func(ctx context.Context, e event.TypedCreateEvent[*v1alpha1.CephClusterConnection], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueueClassesOf(ctx, e.Object, q)
		},
		UpdateFunc: func(ctx context.Context, e event.TypedUpdateEvent[*v1alpha1.CephClusterConnection], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			oldReady := conditions.Get(cephClusterConnectionConditions(e.ObjectOld), v1alpha1.ConditionTypeReady)
			newReady := conditions.Get(cephClusterConnectionConditions(e.ObjectNew), v1alpha1.ConditionTypeReady)
			if e.ObjectOld.Generation != e.ObjectNew.Generation || !conditions.SemanticallyEqual(oldReady, newReady) {
				enqueueClassesOf(ctx, e.ObjectNew, q)
			}
		},
		DeleteFunc: func(ctx context.Context, e event.TypedDeleteEvent[*v1alpha1.CephClusterConnection], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueueClassesOf(ctx, e.Object, q)
		},
	}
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
func shouldEnqueueCephStorageClassUpdate(oldCephSC, newCephSC *v1alpha1.CephStorageClass) bool {
	if newCephSC.DeletionTimestamp != nil {
		return true
	}

	return oldCephSC.Generation != newCephSC.Generation ||
		!cmp.Equal(oldCephSC.Spec, newCephSC.Spec) ||
		!cmp.Equal(oldCephSC.Labels, newCephSC.Labels) ||
		!cmp.Equal(oldCephSC.Annotations, newCephSC.Annotations)
}

func storageClassEngineOptions(reader client.Reader) storageclass.Options {
	return storageclass.Options{
		ManagedBy:      StorageClassManagedByValue,
		Finalizer:      CephStorageClassControllerFinalizerName,
		UncachedReader: reader,
	}
}

// storageClassRecreateOptions are the engine options of reconciling, as opposed
// to deleting, the StorageClass. A change of an immutable field (parameters,
// reclaimPolicy, volumeBindingMode) is applied by deleting and creating the
// StorageClass. Kubernetes reads the StorageClass only to provision and expand
// volumes, so the existing PersistentVolumes and claims of the class are neither
// changed nor removed by it. Provisioning and expansion of the class wait while
// it is absent, which a foreign finalizer or a failed create can stretch over
// several passes; the provisioner retries a pending claim once the new class is
// there. So the recreate goes on while the class has volumes, as before the
// shared engine. Only the deletion of a class in use is refused.
func storageClassRecreateOptions(reader client.Reader) storageclass.Options {
	opts := storageClassEngineOptions(reader)
	opts.DeletionPolicy = storageclass.DeleteAlways
	return opts
}

// RunStorageClassEventReconcile reconciles the StorageClass and, if the
// VolumeSnapshotClass CRD is registered, the VolumeSnapshotClass of one
// CephStorageClass. reader must be an uncached, cluster-wide reader (for
// example mgr.GetAPIReader()): it is required to list the PersistentVolumes
// and PersistentVolumeClaims a StorageClass delete/recreate must not disturb,
// and to confirm deletions that a namespace-scoped manager cache cannot see.
func RunStorageClassEventReconcile(ctx context.Context, cl client.Client, reader client.Reader, log logger.Logger, cephSC *v1alpha1.CephStorageClass, controllerNamespace string, ignoredLabelPrefixes []string) (bool, string, error) {
	log.Debug(fmt.Sprintf("starts reconciliataion of CephStorageClass, name: %s", cephSC.Name))

	opts := storageClassEngineOptions(reader)
	if cephSC.DeletionTimestamp != nil {
		log.Debug(fmt.Sprintf("CephStorageClass %s is being deleted", cephSC.Name))

		shouldRequeue, msg, err := reconcileVolumeSnapshotClassDeleteFunc(ctx, cl, reader, cephSC)
		log.Debug(fmt.Sprintf("ends reconciliataion of VolumeSnapshotClass, name: %s, shouldRequeue: %t, err: %v", cephSC.Name, shouldRequeue, err))
		if err != nil || shouldRequeue {
			return shouldRequeue, msg, err
		}

		outcome, err := storageclass.Delete(ctx, cl, reader, cephSC.Name, opts)
		shouldRequeue, msg, err = engineResult("StorageClass", cephSC.Name, outcome, err)
		log.Debug(fmt.Sprintf("ends reconciliataion of StorageClass, name: %s, shouldRequeue: %t, err: %v", cephSC.Name, shouldRequeue, err))
		if err != nil || shouldRequeue {
			return shouldRequeue, msg, err
		}

		log.Debug(fmt.Sprintf("removing finalizer %s from the CephStorageClass %s", CephStorageClassControllerFinalizerName, cephSC.Name))
		if err := removeFinalizerIfExists(ctx, cl, cephSC, CephStorageClassControllerFinalizerName); err != nil {
			err = fmt.Errorf("[RunStorageClassEventReconcile] unable to remove a finalizer %s from the CephStorageClass %s: %w", CephStorageClassControllerFinalizerName, cephSC.Name, err)
			return true, err.Error(), err
		}

		return false, "", nil
	}

	valid, msg := validateCephStorageClassSpec(cephSC)
	if !valid {
		err := fmt.Errorf("[RunStorageClassEventReconcile] CephStorageClass %s has invalid spec: %s", cephSC.Name, msg)
		return false, msg, err
	}
	log.Debug(fmt.Sprintf("CephStorageClass %s has valid spec", cephSC.Name))

	added, err := addFinalizerIfNotExists(ctx, cl, cephSC, CephStorageClassControllerFinalizerName)
	if err != nil {
		err = fmt.Errorf("[RunStorageClassEventReconcile] unable to add a finalizer %s to the CephStorageClass %s: %w", CephStorageClassControllerFinalizerName, cephSC.Name, err)
		return true, err.Error(), err
	}
	log.Debug(fmt.Sprintf("finalizer %s was added to the CephStorageClass %s: %t", CephStorageClassControllerFinalizerName, cephSC.Name, added))

	clusterConnection, clusterID, err := getClusterConnection(ctx, cl, cephSC)
	var waitErr *waitingForConnectionError
	if errors.As(err, &waitErr) {
		return true, err.Error(), err
	}
	if err != nil {
		err = fmt.Errorf("[RunStorageClassEventReconcile] unable to get clusterID for CephStorageClass %s: %w", cephSC.Name, err)
		return true, err.Error(), err
	}

	desired, err := ConfigureStorageClass(cephSC, controllerNamespace, clusterID, ignoredLabelPrefixes)
	if err != nil {
		err = fmt.Errorf("[RunStorageClassEventReconcile] unable to configure a Storage Class for the CephStorageClass %s: %w", cephSC.Name, err)
		return false, err.Error(), err
	}
	outcome, err := storageclass.Reconcile(ctx, cl, desired, storageClassRecreateOptions(reader))
	shouldRequeue, msg, err := engineResult("StorageClass", cephSC.Name, outcome, err)
	log.Debug(fmt.Sprintf("ends reconciliataion of StorageClass, name: %s, shouldRequeue: %t, err: %v", cephSC.Name, shouldRequeue, err))
	if err != nil || shouldRequeue {
		return shouldRequeue, msg, err
	}

	// The VolumeSnapshotClass is reconciled after the StorageClass so that a
	// class that exists is always one whose snapshots can be taken.
	shouldRequeue, msg, err = reconcileVolumeSnapshotClass(ctx, cl, cephSC, clusterID, controllerNamespace)
	log.Debug(fmt.Sprintf("ends reconciliataion of VolumeSnapshotClass, name: %s, shouldRequeue: %t, err: %v", cephSC.Name, shouldRequeue, err))
	if err != nil || shouldRequeue {
		return shouldRequeue, msg, err
	}

	log.Debug(fmt.Sprintf("finish all reconciliations for CephStorageClass %q.", cephSC.Name))

	if err := connectionNotReady(clusterConnection); err != nil {
		log.Info(fmt.Sprintf("CephStorageClass %s waits for its connection: %s", cephSC.Name, err))
		return false, err.Error(), err
	}

	return false, msg, nil
}
