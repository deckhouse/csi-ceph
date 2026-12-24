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

	"github.com/deckhouse/module-sdk/pkg"
	"github.com/deckhouse/module-sdk/pkg/registry"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/csi-ceph/api/v1alpha2"
	"github.com/deckhouse/csi-ceph/hooks/go/consts"
	"github.com/deckhouse/sds-common-lib/kubeclient"
	"github.com/deckhouse/sds-common-lib/modulehooks"
)

var _ = registry.RegisterFunc(&pkg.HookConfig{
	OnBeforeDeleteHelm: &pkg.OrderedConfig{Order: 10},
}, handlerWaitForRewriteOnModuleDelete)

var _ = registry.RegisterFunc(&pkg.HookConfig{
	OnAfterDeleteHelm: &pkg.OrderedConfig{Order: 10},
}, handlerRemoveFinalizersOnModuleDelete)

func handlerWaitForRewriteOnModuleDelete(ctx context.Context, _ *pkg.HookInput) error {
	cl, err := kubeclient.New(extv1.AddToScheme)
	if err != nil {
		return fmt.Errorf("initialize storage rewrite preflight: %w", err)
	}
	return requireCompletedRewrite(ctx, cl)
}

func requireCompletedRewrite(ctx context.Context, cl client.Client) error {
	for _, resource := range consts.CRGVKsForFinalizerRemoval {
		if resource.CRDName == "" {
			continue
		}
		crd, version, err := getStorageCRD(ctx, cl, resource.CRDName)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if version != v1alpha2.APIVersion || !slices.Contains(crd.Status.StoredVersions, "v1alpha1") {
			continue
		}
		want := fmt.Sprintf("%s:%d", crd.UID, crd.Generation)
		if crd.Annotations[v1alpha2.StorageRewriteAnnotation] == want {
			continue
		}
		// Without objects there is nothing to rewrite. Do not wait for a
		// controller that may never have started.
		exist, err := hasStoredObjects(ctx, cl, schema.GroupVersionKind{Group: resource.Group, Version: version, Kind: resource.Kind + "List"})
		if err != nil {
			return fmt.Errorf("cannot remove the conversion webhook: storage rewrite is not completed for %s and listing its objects in %s failed: %w", crd.Name, version, err)
		}
		if exist {
			return fmt.Errorf("cannot remove the conversion webhook before storage rewrite completes for %s: objects exist and the rewrite checkpoint is missing or stale", crd.Name)
		}
	}
	return nil
}

// hasStoredObjects reports whether any object is stored or returns an error. In
// Kubernetes 1.31.0-1.31.7 and 1.32.0-1.32.3 the watch cache silently and
// permanently misses an object written while its conversion failed, and it
// serves a LIST without a resource version. These versions read a LIST at an
// exact revision from etcd, so the first request only learns the current revision.
func hasStoredObjects(ctx context.Context, cl client.Reader, listKind schema.GroupVersionKind) (bool, error) {
	exist := false
	err := retry.OnError(retry.DefaultRetry, apierrors.IsResourceExpired, func() error {
		current := &unstructured.UnstructuredList{}
		current.SetGroupVersionKind(listKind)
		if err := cl.List(ctx, current, client.Limit(1)); err != nil {
			return err
		}
		stored := &unstructured.UnstructuredList{}
		stored.SetGroupVersionKind(listKind)
		err := cl.List(ctx, stored, &client.ListOptions{Limit: 1, Raw: &metav1.ListOptions{
			ResourceVersion: current.GetResourceVersion(), ResourceVersionMatch: metav1.ResourceVersionMatchExact,
		}})
		exist = len(stored.Items) != 0
		return err
	})
	return exist, err
}

func handlerRemoveFinalizersOnModuleDelete(ctx context.Context, _ *pkg.HookInput) error {
	cl, err := kubeclient.New(clientgoscheme.AddToScheme, extv1.AddToScheme)
	if err != nil {
		return fmt.Errorf("initialize Kubernetes client: %w", err)
	}
	return cleanup(ctx, cl)
}

// cleanup releases every finalizer the module's controllers install, so that
// module uninstall does not hang on a StorageClass or custom resource whose
// controller has already been removed and can no longer release it.
func cleanup(ctx context.Context, cl client.Client) error {
	var result error
	resources := make([]modulehooks.CustomResource, 0, len(consts.CRGVKsForFinalizerRemoval))
	for _, cr := range consts.CRGVKsForFinalizerRemoval {
		version := cr.Version
		if cr.CRDName != "" {
			// Helm has already removed the conversion webhook. Use the storage
			// version so cleaning finalizers does not depend on conversion.
			_, stored, err := getStorageCRD(ctx, cl, cr.CRDName)
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				result = errors.Join(result, err)
				continue
			}
			version = stored
		}
		resources = append(resources, modulehooks.CustomResource{
			Group: cr.Group, Version: version, Kind: cr.Kind, Namespaced: cr.Namespaced,
		})
	}
	return errors.Join(result, modulehooks.RemoveOnDelete(ctx, cl, modulehooks.DeleteOptions{
		Namespace:       consts.ModuleNamespace,
		Provisioners:    consts.AllowedProvisioners,
		CustomResources: resources,
		Finalizers: []string{
			"storage.deckhouse.io/ceph-cluster-connection-controller",
			"storage.deckhouse.io/ceph-storage-class-controller",
			"storage.deckhouse.io/ceph-cluster-authentication-controller",
		},
	}))
}

func getStorageCRD(ctx context.Context, cl client.Client, name string) (*extv1.CustomResourceDefinition, string, error) {
	crd := &extv1.CustomResourceDefinition{}
	if err := cl.Get(ctx, client.ObjectKey{Name: name}, crd); err != nil {
		return nil, "", fmt.Errorf("get storage version for %s: %w", name, err)
	}
	for _, version := range crd.Spec.Versions {
		if version.Storage && version.Served {
			return crd, version.Name, nil
		}
	}
	return nil, "", fmt.Errorf("CRD %s has no served storage version", name)
}
