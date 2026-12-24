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

package rbdcapacity

import (
	"github.com/prometheus/client_golang/prometheus"
)

var readDesc = prometheus.NewDesc(
	"csi_ceph_rbd_capacity_read_success",
	"1 when the last read of the space of the RBD pools of the CephClusterConnection succeeded, 0 when it failed.",
	[]string{"cephclusterconnection"},
	nil,
)

var osdsReachableDesc = prometheus.NewDesc(
	"csi_ceph_osds_reachable",
	"1 when an OSD of the RBD pool answered the controller on the last check, 0 when it did not answer in time. Absent when the check could not be made.",
	[]string{"cephclusterconnection", "pool"},
	nil,
)

type Collector struct {
	Publisher *Publisher
}

func (c Collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- readDesc
	ch <- osdsReachableDesc
}

func (c Collector) Collect(ch chan<- prometheus.Metric) {
	for name, ok := range c.Publisher.Reads() {
		value := 0.0
		if ok {
			value = 1
		}
		ch <- prometheus.MustNewConstMetric(readDesc, prometheus.GaugeValue, value, name)
	}
	for key, ok := range c.Publisher.osdsReachable() {
		value := 0.0
		if ok {
			value = 1
		}
		ch <- prometheus.MustNewConstMetric(osdsReachableDesc, prometheus.GaugeValue, value, key.connection, key.pool)
	}
}
