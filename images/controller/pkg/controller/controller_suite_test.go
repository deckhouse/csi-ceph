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

package controller_test

import (
	"fmt"
	"os"
	"testing"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/apps/v1"
	sv1 "k8s.io/api/storage/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/deckhouse/csi-ceph/api/v1alpha1"
)

func TestController(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Controller Suite")
}

func NewFakeClient() client.Client {
	resourcesSchemeFuncs := []func(*apiruntime.Scheme) error{
		v1alpha1.AddToScheme,
		clientgoscheme.AddToScheme,
		extv1.AddToScheme,
		v1.AddToScheme,
		sv1.AddToScheme,
		snapshotv1.AddToScheme,
	}
	scheme := apiruntime.NewScheme()
	for _, f := range resourcesSchemeFuncs {
		err := f(scheme)
		if err != nil {
			println(fmt.Sprintf("Error adding scheme: %s", err))
			os.Exit(1)
		}
	}

	// The snapshotclass engine discovers the VolumeSnapshotClass API through
	// the client's RESTMapper, not through the scheme: a fake client without
	// one configured reports every optional API as absent, which would skip
	// VolumeSnapshotClass reconciliation in every test below, silently.
	snapshotGV := schema.GroupVersion{Group: snapshotv1.GroupName, Version: snapshotv1.SchemeGroupVersion.Version}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{snapshotGV})
	mapper.Add(snapshotGV.WithKind("VolumeSnapshotClass"), meta.RESTScopeRoot)
	mapper.Add(snapshotGV.WithKind("VolumeSnapshotContent"), meta.RESTScopeRoot)

	// See https://github.com/kubernetes-sigs/controller-runtime/issues/2362#issuecomment-1837270195
	builder := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(mapper).
		WithStatusSubresource(&v1alpha1.CephStorageClass{}, &v1alpha1.CephClusterConnection{}, &v1alpha1.CephClusterAuthentication{})

	cl := builder.Build()
	return cl
}
