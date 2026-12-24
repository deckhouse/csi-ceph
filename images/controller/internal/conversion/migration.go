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

package conversion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-logr/logr"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	extclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/typed/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"

	"github.com/deckhouse/csi-ceph/api/v1alpha2"
)

const rewriteAnnotation = v1alpha2.StorageRewriteAnnotation

type migrator struct {
	crds      extclient.CustomResourceDefinitionInterface
	objects   dynamic.Interface
	caPath    string
	firstPass map[string]string
	log       logr.Logger
}

func (*migrator) NeedLeaderElection() bool { return true }

func (m *migrator) Start(ctx context.Context) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := m.reconcile(ctx); err != nil && ctx.Err() == nil {
			m.log.Error(err, "storage rewrite will retry")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (m *migrator) reconcile(ctx context.Context) error {
	ca, err := readCA(m.caPath)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range crdNames {
		if err := m.reconcileCRD(ctx, name, ca); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

func (m *migrator) reconcileCRD(ctx context.Context, name string, ca []byte) error {
	crd, err := m.crds.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if !needsRewrite(crd) {
		delete(m.firstPass, name)
		return nil
	}
	if !configuredForCA(crd, ca) {
		delete(m.firstPass, name)
		return errors.New("waiting for conversion webhook configuration")
	}
	if err := m.rewrite(ctx, crd); err != nil {
		delete(m.firstPass, name)
		return err
	}
	id := rewriteID(crd)
	// HA API servers adopt new CRD storage handlers asynchronously. Run a
	// second pass on another tick, starting over after leader changes.
	if m.firstPass[name] != id {
		m.firstPass[name] = id
		return nil
	}
	// This records completed passes, not proof that all objects are migrated.
	// Keep status.storedVersions intact until storage is verified separately.
	raw, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"uid": crd.UID, "resourceVersion": crd.ResourceVersion,
		"annotations": map[string]string{rewriteAnnotation: id},
	}})
	if err != nil {
		return err
	}
	_, err = m.crds.Patch(ctx, name, types.MergePatchType, raw, metav1.PatchOptions{})
	return err
}

func rewriteID(crd *extv1.CustomResourceDefinition) string {
	return fmt.Sprintf("%s:%d", crd.UID, crd.Generation)
}

func needsRewrite(crd *extv1.CustomResourceDefinition) bool {
	if crd.DeletionTimestamp != nil || crd.Annotations[rewriteAnnotation] == rewriteID(crd) ||
		!slices.Contains(crd.Status.StoredVersions, "v1alpha1") || !slices.Contains(crd.Status.StoredVersions, "v1alpha2") {
		return false
	}
	for _, version := range crd.Spec.Versions {
		if version.Storage {
			return version.Served && version.Name == "v1alpha2"
		}
	}
	return false
}

func (m *migrator) rewrite(ctx context.Context, crd *extv1.CustomResourceDefinition) error {
	resource := m.objects.Resource(schema.GroupVersionResource{
		Group: crd.Spec.Group, Version: "v1alpha2", Resource: crd.Spec.Names.Plural,
	})
	objects, err := listStored(ctx, resource)
	if err != nil {
		return fmt.Errorf("list: %s", apierrors.ReasonForError(err))
	}
	for i := range objects {
		obj := &objects[i]
		// Let the API server serialize its own object without sending
		// credentials or sensitive-field placeholders back to it.
		raw, err := json.Marshal(map[string]any{"metadata": map[string]any{
			"uid": obj.GetUID(), "resourceVersion": obj.GetResourceVersion(),
		}})
		if err != nil {
			return err
		}
		if _, err := resource.Patch(ctx, obj.GetName(), types.MergePatchType, raw, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("patch %s: %s", obj.GetName(), apierrors.ReasonForError(err))
		}
	}
	return nil
}

// listStored returns every stored object or an error. In Kubernetes 1.31.0-1.31.7
// and 1.32.0-1.32.3 the watch cache silently and permanently misses an object
// written while its conversion failed, and it serves a LIST without a resource
// version. These versions read a LIST at an exact revision from etcd, so the
// first request only learns the current revision.
func listStored(ctx context.Context, resource dynamic.ResourceInterface) ([]unstructured.Unstructured, error) {
	var objects []unstructured.Unstructured
	err := retry.OnError(retry.DefaultRetry, apierrors.IsResourceExpired, func() error {
		objects = nil
		current, err := resource.List(ctx, metav1.ListOptions{Limit: 1})
		if err != nil {
			return err
		}
		opts := metav1.ListOptions{
			Limit: 100, ResourceVersion: current.GetResourceVersion(), ResourceVersionMatch: metav1.ResourceVersionMatchExact,
		}
		for {
			page, err := resource.List(ctx, opts)
			if err != nil {
				return err
			}
			objects = append(objects, page.Items...)
			if page.GetContinue() == "" {
				return nil
			}
			// The token carries the revision; the API rejects both together.
			opts = metav1.ListOptions{Limit: 100, Continue: page.GetContinue()}
		}
	})
	return objects, err
}
