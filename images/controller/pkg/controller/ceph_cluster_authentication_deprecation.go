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

package controller

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/sds-common-lib/logger"
)

const (
	CephClusterAuthenticationDeprecationWarning = "storage.deckhouse.io/v1alpha1 CephClusterAuthentication is deprecated and will be removed; set userID and userKey in the CephClusterConnection instead"

	deprecatedResourceListTimeout = 5 * time.Second
)

var deprecatedResourceDesc = prometheus.NewDesc(
	"csi_ceph_deprecated_resource",
	"1 for every resource of a kind the module deprecated and will remove.",
	[]string{"kind", "name"},
	nil,
)

type withoutOwnDeprecationWarning struct {
	next rest.WarningHandlerWithContext
}

func (h withoutOwnDeprecationWarning) HandleWarningHeaderWithContext(ctx context.Context, code int, agent, message string) {
	if message == CephClusterAuthenticationDeprecationWarning {
		return
	}
	h.next.HandleWarningHeaderWithContext(ctx, code, agent, message)
}

func DropOwnDeprecationWarning(cfg *rest.Config, next rest.WarningHandlerWithContext) {
	cfg.WarningHandler = nil
	cfg.WarningHandlerWithContext = withoutOwnDeprecationWarning{next: next}
}

type DeprecatedResourceCollector struct {
	Reader  client.Reader
	Elected <-chan struct{}
	Log     logger.Logger
}

func (c DeprecatedResourceCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- deprecatedResourceDesc
}

func (c DeprecatedResourceCollector) Collect(ch chan<- prometheus.Metric) {
	select {
	case <-c.Elected:
	default:
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), deprecatedResourceListTimeout)
	defer cancel()

	var list v1alpha1.CephClusterAuthenticationList
	if err := c.Reader.List(ctx, &list); err != nil {
		c.Log.Error("unable to list the CephClusterAuthentications for the deprecated resource metric", logger.Err(err))
		return
	}
	for _, cca := range list.Items {
		ch <- prometheus.MustNewConstMetric(deprecatedResourceDesc, prometheus.GaugeValue, 1, "CephClusterAuthentication", cca.Name)
	}
}
