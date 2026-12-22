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
	"errors"
	"testing"
	"time"

	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	extfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestReplacementWaitsAfterPublishingTrust(t *testing.T) {
	objects := make([]runtime.Object, 0, len(crdNames))
	for _, name := range crdNames {
		objects = append(objects, &extv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	client := extfake.NewSimpleClientset(objects...)
	ctx := t.Context()
	if err := initialize(ctx, client, []byte("old-ca")); err != nil {
		t.Fatal(err)
	}

	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := initialize(short, client, []byte("new-ca")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("replacement did not wait for the dual bundle to propagate: %v", err)
	}
	crds := client.ApiextensionsV1().CustomResourceDefinitions()
	for _, name := range crdNames {
		crd, err := crds.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !configuredForCA(crd, []byte("old-ca")) || !configuredForCA(crd, []byte("new-ca")) {
			t.Fatalf("%s does not trust both generations before the replacement starts", name)
		}
		value := crd.Annotations[rotationAnnotation]
		if value == "" {
			t.Fatalf("%s has no trust publication timestamp", name)
		}
	}
}
