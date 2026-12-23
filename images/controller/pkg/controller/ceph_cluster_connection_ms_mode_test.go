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

package controller_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/deckhouse/csi-ceph/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/config"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/controller"
	"github.com/deckhouse/csi-ceph/images/controller/pkg/internal"
	"github.com/deckhouse/sds-common-lib/logger"
)

const msModeTestNamespace = "test-namespace"

func msModeConnection(name, clusterID string, monitors ...string) *v1alpha1.CephClusterConnection {
	return &v1alpha1.CephClusterConnection{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.CephClusterConnectionSpec{ClusterID: clusterID, Monitors: monitors, UserID: "user", UserKey: "key"},
	}
}

func reconcileMsModeConnection(t *testing.T, cl client.Client, name string) {
	t.Helper()
	connection := &v1alpha1.CephClusterConnection{}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: name}, connection); err != nil {
		t.Fatal(err)
	}
	if _, _, err := controller.RunCephClusterConnectionEventReconcile(context.Background(), cl, logger.NewNop(), connection, msModeTestNamespace); err != nil {
		t.Fatalf("reconciling %s: %v", name, err)
	}
}

func configJSON(t *testing.T, cl client.Client) string {
	t.Helper()
	configMap := &corev1.ConfigMap{}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: internal.CSICephConfigMapName, Namespace: msModeTestNamespace}, configMap); err != nil {
		t.Fatal(err)
	}
	return configMap.Data["config.json"]
}

func kernelMountOptions(t *testing.T, cl client.Client) map[string]string {
	t.Helper()
	var entries []struct {
		ClusterID string `json:"clusterID"`
		CephFS    struct {
			KernelMountOptions string `json:"kernelMountOptions"`
		} `json:"cephFS"`
	}
	if err := json.Unmarshal([]byte(configJSON(t, cl)), &entries); err != nil {
		t.Fatal(err)
	}
	options := map[string]string{}
	for _, entry := range entries {
		options[entry.ClusterID] = entry.CephFS.KernelMountOptions
	}
	return options
}

func TestCephFSKernelMountOptions(t *testing.T) {
	const msgr2 = "ms_mode=prefer-crc"

	cases := []struct {
		name      string
		msCrcData string
		monitors  [][]string
		want      string
	}{
		{name: "only 3300", monitors: [][]string{{"10.0.0.1:3300", "10.0.0.2:3300"}}, want: msgr2},
		{name: "only 3300, IPv6 and a name", monitors: [][]string{{"[fd00::1]:3300", "mon.example.com:3300"}}, want: msgr2},
		{name: "only 3300, msCrcData set to true", msCrcData: "true", monitors: [][]string{{"10.0.0.1:3300"}}, want: msgr2},
		{name: "only 6789", monitors: [][]string{{"10.0.0.1:6789", "10.0.0.2:6789"}}},
		{name: "every monitor with both ports", monitors: [][]string{{"10.0.0.1:3300", "10.0.0.1:6789"}}},
		{name: "one monitor without a port", monitors: [][]string{{"10.0.0.1:3300", "10.0.0.2"}}},
		{name: "IPv6 address that ends in 3300", monitors: [][]string{{"fd00::3300"}}},
		{name: "only 3300, msCrcData off", msCrcData: "false", monitors: [][]string{{"10.0.0.1:3300"}}},
		{name: "only 6789, msCrcData off", msCrcData: "false", monitors: [][]string{{"10.0.0.1:6789"}}},
		{name: "two connections, both 3300", monitors: [][]string{{"10.0.0.1:3300"}, {"10.0.0.2:3300"}}, want: msgr2},
		{name: "two connections, 3300 and 6789", monitors: [][]string{{"10.0.0.1:3300"}, {"10.0.0.1:6789"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.MsCrcDataEnvName, tc.msCrcData)
			cl := NewFakeClient()
			var names []string
			for i, monitors := range tc.monitors {
				connection := msModeConnection(fmt.Sprintf("connection-%d", i), "cluster", monitors...)
				if err := cl.Create(context.Background(), connection); err != nil {
					t.Fatal(err)
				}
				names = append(names, connection.Name)
			}
			for _, name := range names {
				reconcileMsModeConnection(t, cl, name)
				if got := kernelMountOptions(t, cl)["cluster"]; got != tc.want {
					t.Errorf("kernelMountOptions after reconciling %s = %q, want %q", name, got, tc.want)
				}
			}
			if tc.want == "" && strings.Contains(configJSON(t, cl), "kernelMountOptions") {
				t.Errorf("config.json has the kernelMountOptions key: %s", configJSON(t, cl))
			}
		})
	}
}

func TestCephFSKernelMountOptionsFollowTheMonitors(t *testing.T) {
	t.Setenv(config.MsCrcDataEnvName, "")
	cl := NewFakeClient()
	for _, connection := range []*v1alpha1.CephClusterConnection{
		msModeConnection("changed", "cluster-a", "10.0.0.1:6789"),
		msModeConnection("other", "cluster-b", "10.0.1.1:6789"),
	} {
		if err := cl.Create(context.Background(), connection); err != nil {
			t.Fatal(err)
		}
		reconcileMsModeConnection(t, cl, connection.Name)
	}

	for _, step := range []struct{ monitor, want string }{
		{"10.0.0.1:3300", "ms_mode=prefer-crc"},
		{"10.0.0.1:6789", ""},
	} {
		connection := &v1alpha1.CephClusterConnection{}
		if err := cl.Get(context.Background(), client.ObjectKey{Name: "changed"}, connection); err != nil {
			t.Fatal(err)
		}
		connection.Spec.Monitors = []string{step.monitor}
		if err := cl.Update(context.Background(), connection); err != nil {
			t.Fatal(err)
		}
		reconcileMsModeConnection(t, cl, "changed")

		options := kernelMountOptions(t, cl)
		if options["cluster-a"] != step.want || options["cluster-b"] != "" {
			t.Errorf("kernelMountOptions with %s = %v, want %q for cluster-a and none for cluster-b", step.monitor, options, step.want)
		}
	}
}
