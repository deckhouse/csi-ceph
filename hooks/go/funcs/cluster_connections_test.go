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
	"slices"
	"testing"
	"testing/synctest"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// staleCache answers as kube-apiserver 1.31.0 with a watch cache that has missed
// a connection: only a LIST at an exact revision reads etcd.
type staleCache struct {
	client.Reader
	t *testing.T
	// convertible lists the versions etcd can be read in without the webhook.
	convertible []string
	// expired is the number of continue tokens refused as expired.
	expired int
	// delay is how long each answer takes.
	delay time.Duration
	// afterExpired is called with the first request after an expired token.
	afterExpired func(ctx context.Context) error
	seenExpired  bool
}

const staleCacheObjects = connectionsPageSize + 1

func (c *staleCache) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(c.delay):
	}
	if c.seenExpired && c.afterExpired != nil {
		do := c.afterExpired
		c.afterExpired = nil
		if err := do(ctx); err != nil {
			return err
		}
	}
	opts := (&client.ListOptions{}).ApplyOptions(options)
	raw := opts.Raw
	if raw == nil {
		raw = &metav1.ListOptions{}
	}
	page := list.(*unstructured.UnstructuredList)
	add := func(from, to int) {
		for i := from; i < to; i++ {
			obj := unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"clusterID": "cluster"}}}
			obj.SetName(fmt.Sprintf("connection-%03d", i))
			page.Items = append(page.Items, obj)
		}
	}
	exact := raw.ResourceVersionMatch == metav1.ResourceVersionMatchExact
	if !exact && opts.Continue == "" {
		add(1, 2)
		page.SetResourceVersion("42")
		return nil
	}
	if exact && (raw.ResourceVersion != "42" || opts.Continue != "") || opts.Limit != connectionsPageSize {
		c.t.Errorf("unexpected options: %+v, raw %+v", opts, raw)
	}
	if !slices.Contains(c.convertible, page.GroupVersionKind().Version) {
		return errors.New("conversion webhook for storage.deckhouse.io failed")
	}
	if exact {
		add(0, connectionsPageSize)
		page.SetContinue("next")
		return nil
	}
	if c.expired > 0 {
		c.expired--
		c.seenExpired = true
		return apierrors.NewResourceExpired("the token has expired")
	}
	add(connectionsPageSize, staleCacheObjects)
	return nil
}

// A connection that the hook does not see makes it move the snapshots to
// another connection of the same cluster for good.
func TestListClusterConnectionsIsCompleteOrFails(t *testing.T) {
	for _, version := range []string{"v1alpha1", "v1alpha2"} {
		t.Run("stored in "+version, func(t *testing.T) {
			got, err := ListClusterConnections(t.Context(), &staleCache{t: t, convertible: []string{version}, expired: 1})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != staleCacheObjects || got[0].Name != "connection-000" || got[len(got)-1].Name != fmt.Sprintf("connection-%03d", connectionsPageSize) {
				t.Fatalf("got %d connections, want %d", len(got), staleCacheObjects)
			}
		})
	}
	// Every request is in time, all of them together take longer than one may.
	t.Run("slow", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			got, err := ListClusterConnections(t.Context(), &staleCache{t: t, convertible: []string{"v1alpha2"}, expired: 1, delay: readTimeout / 2})
			if err != nil || len(got) != staleCacheObjects {
				t.Fatalf("got %d connections, %v, want %d", len(got), err, staleCacheObjects)
			}
		})
	})
	t.Run("hanging", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			_, err := ListClusterConnections(t.Context(), &staleCache{t: t, delay: time.Hour})
			if !errors.Is(err, ErrConversionUnavailable) || time.Since(start) != 2*readTimeout {
				t.Fatalf("got %v after %s, want ErrConversionUnavailable after one request in each version", err, time.Since(start))
			}
		})
	})
	// The errors that follow an expired revision must not turn into it.
	t.Run("hanging after an expired revision", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cache := &staleCache{t: t, convertible: []string{"v1alpha1", "v1alpha2"}, expired: 1}
			cache.afterExpired = func(ctx context.Context) error {
				cache.convertible = []string{"v1alpha1"}
				<-ctx.Done()
				return ctx.Err()
			}
			got, err := ListClusterConnections(t.Context(), cache)
			if err != nil || len(got) != staleCacheObjects {
				t.Fatalf("got %d connections, %v, want %d from the other version", len(got), err, staleCacheObjects)
			}
		})
	})
	t.Run("stopped after an expired revision", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cache := &staleCache{t: t, convertible: []string{"v1alpha2"}, expired: 1}
		cache.afterExpired = func(ctx context.Context) error {
			cancel()
			return ctx.Err()
		}
		_, err := ListClusterConnections(ctx, cache)
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrConversionUnavailable) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	})
	t.Run("stored in both", func(t *testing.T) {
		got, err := ListClusterConnections(t.Context(), &staleCache{t: t})
		if !errors.Is(err, ErrConversionUnavailable) || len(got) != 0 {
			t.Fatalf("got %v, %v, want ErrConversionUnavailable", got, err)
		}
	})
	t.Run("expired for good", func(t *testing.T) {
		got, err := ListClusterConnections(t.Context(), &staleCache{t: t, convertible: []string{"v1alpha2"}, expired: 1000})
		if err == nil || errors.Is(err, ErrConversionUnavailable) || len(got) != 0 {
			t.Fatalf("got %d connections, %v, want the API error", len(got), err)
		}
	})
}
