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
	"errors"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/api/v1alpha2"
)

const (
	CephClusterConnectionKind = "CephClusterConnection"
	CephStorageClassKind      = v1alpha2.CephStorageClassKind
)

// ErrConversionUnavailable reports resources that neither API version can read
// without the conversion webhook.
var ErrConversionUnavailable = errors.New("the conversion webhook is unavailable")

// readTimeout bounds one request: kube-apiserver may hold it or keep answering
// 429 while it cannot convert the objects.
const readTimeout = 10 * time.Second

// errReadTimeout tells a request that took too long from the end of the hook.
var errReadTimeout = errors.New("the request took too long")

// request runs one request of a read within readTimeout.
func request(ctx context.Context, do func(ctx context.Context) error) error {
	requestCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	err := do(requestCtx)
	if err != nil && requestCtx.Err() != nil && ctx.Err() == nil {
		return fmt.Errorf("%w: %w", errReadTimeout, err)
	}
	return err
}

// ClusterConnection is what the hooks need to know of a CephClusterConnection.
type ClusterConnection struct {
	Name      string
	ClusterID string
}

// The hooks run before Helm brings the controller, and with it the conversion
// webhook, back. Without the webhook an object can be read only in the version
// it is stored in: v1alpha2 once the controller has rewritten it, v1alpha1 when
// the module was disabled before the storage version changed.
func readAnyVersion(ctx context.Context, read func(version string) error) error {
	var unavailable error
	for _, version := range []string{v1alpha2.APIVersion, v1alpha1.APIVersion} {
		err := read(version)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil || !conversionUnavailable(err) {
			return fmt.Errorf("read in %s: %w", version, err)
		}
		unavailable = errors.Join(unavailable, fmt.Errorf("read in %s: %w", version, err))
	}
	return fmt.Errorf("%w: %w", ErrConversionUnavailable, unavailable)
}

func conversionUnavailable(err error) bool {
	return errors.Is(err, errReadTimeout) || strings.Contains(err.Error(), "conversion webhook") ||
		apierrors.IsTooManyRequests(err) || apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err)
}

// GetCephResource reads the object, whichever version it is stored in. The
// fields of its spec are the ones of the version it was read in.
func GetCephResource(ctx context.Context, cl client.Reader, kind, name string) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	err := readAnyVersion(ctx, func(version string) error {
		obj = &unstructured.Unstructured{}
		obj.SetGroupVersionKind(schema.GroupVersionKind{Group: v1alpha2.APIGroup, Version: version, Kind: kind})
		return request(ctx, func(ctx context.Context) error { return cl.Get(ctx, client.ObjectKey{Name: name}, obj) })
	})
	if err != nil {
		return nil, fmt.Errorf("get %s %s: %w", kind, name, err)
	}
	return obj, nil
}

// connectionsPageSize is the number of connections read in one request.
const connectionsPageSize = 100

// ListClusterConnections returns ErrConversionUnavailable when the connections
// are stored in both versions and there is no webhook.
func ListClusterConnections(ctx context.Context, cl client.Reader) ([]ClusterConnection, error) {
	var connections []ClusterConnection
	err := readAnyVersion(ctx, func(version string) error {
		items, err := listClusterConnections(ctx, cl, version)
		if err != nil {
			return err
		}
		connections = make([]ClusterConnection, 0, len(items))
		for i := range items {
			clusterID, _, _ := unstructured.NestedString(items[i].Object, "spec", "clusterID")
			connections = append(connections, ClusterConnection{Name: items[i].GetName(), ClusterID: clusterID})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list CephClusterConnections: %w", err)
	}
	return connections, nil
}

// listClusterConnections returns every connection or fails. It starts again when
// the revision has expired. retry.OnError does not fit: it would replace a
// timeout that follows an expired revision with the earlier error.
func listClusterConnections(ctx context.Context, cl client.Reader, version string) ([]unstructured.Unstructured, error) {
	const attempts = 5
	for attempt := 1; ; attempt++ {
		connections, err := listClusterConnectionsOnce(ctx, cl, version)
		if !apierrors.IsResourceExpired(err) || attempt == attempts {
			return connections, err
		}
	}
}

// listClusterConnectionsOnce reads the connections at one revision. On Kubernetes
// 1.31.0-1.31.7 and 1.32.0-1.32.3 the watch cache silently misses an object
// written while its conversion failed, and it serves a LIST without a resource
// version. These versions read a LIST at an exact revision from etcd, so the
// first request only learns the current revision.
func listClusterConnectionsOnce(ctx context.Context, cl client.Reader, version string) ([]unstructured.Unstructured, error) {
	list := func(opts *client.ListOptions) (*unstructured.UnstructuredList, error) {
		page := &unstructured.UnstructuredList{}
		page.SetGroupVersionKind(schema.GroupVersionKind{Group: v1alpha2.APIGroup, Version: version, Kind: CephClusterConnectionKind + "List"})
		return page, request(ctx, func(ctx context.Context) error { return cl.List(ctx, page, opts) })
	}
	current, err := list(&client.ListOptions{Limit: 1})
	if err != nil {
		return nil, err
	}
	var connections []unstructured.Unstructured
	opts := &client.ListOptions{Limit: connectionsPageSize, Raw: &metav1.ListOptions{
		ResourceVersion: current.GetResourceVersion(), ResourceVersionMatch: metav1.ResourceVersionMatchExact,
	}}
	for {
		page, err := list(opts)
		if err != nil {
			return nil, err
		}
		connections = append(connections, page.Items...)
		if page.GetContinue() == "" {
			return connections, nil
		}
		// The token carries the revision; the API rejects both together.
		opts = &client.ListOptions{Limit: connectionsPageSize, Continue: page.GetContinue()}
	}
}
