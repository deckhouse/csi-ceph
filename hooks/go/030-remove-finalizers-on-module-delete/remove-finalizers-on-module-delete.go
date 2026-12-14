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

	"github.com/deckhouse/module-sdk/pkg"
	"github.com/deckhouse/module-sdk/pkg/registry"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	"github.com/deckhouse/csi-ceph/hooks/go/consts"
	"github.com/deckhouse/sds-common-lib/kubeclient"
	"github.com/deckhouse/sds-common-lib/modulehooks"
)

var _ = registry.RegisterFunc(&pkg.HookConfig{
	OnAfterDeleteHelm: &pkg.OrderedConfig{Order: 10},
}, handlerRemoveFinalizersOnModuleDelete)

func handlerRemoveFinalizersOnModuleDelete(ctx context.Context, _ *pkg.HookInput) error {
	cl, err := kubeclient.New(clientgoscheme.AddToScheme)
	if err != nil {
		return fmt.Errorf("initialize Kubernetes client: %w", err)
	}

	return modulehooks.RemoveOnDelete(ctx, cl, cleanupOptions())
}

// cleanupOptions lists every finalizer the module's controllers install, so
// that module uninstall does not hang on a StorageClass or custom resource
// whose controller has already been removed and can no longer release it.
func cleanupOptions() modulehooks.DeleteOptions {
	resources := make([]modulehooks.CustomResource, 0, len(consts.CRGVKsForFinalizerRemoval))
	for _, cr := range consts.CRGVKsForFinalizerRemoval {
		resources = append(resources, modulehooks.CustomResource{
			Group: cr.Group, Version: cr.Version, Kind: cr.Kind, Namespaced: cr.Namespaced,
		})
	}
	return modulehooks.DeleteOptions{
		Namespace:       consts.ModuleNamespace,
		Provisioners:    consts.AllowedProvisioners,
		CustomResources: resources,
		Finalizers: []string{
			"storage.deckhouse.io/ceph-cluster-connection-controller",
			"storage.deckhouse.io/ceph-storage-class-controller",
			"storage.deckhouse.io/ceph-cluster-authentication-controller",
		},
	}
}
