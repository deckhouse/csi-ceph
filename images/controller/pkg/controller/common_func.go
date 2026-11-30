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

package controller

import (
	"context"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func removeFinalizerIfExists(ctx context.Context, cl client.Client, obj metav1.Object, finalizerName string) error {
	if !slices.Contains(obj.GetFinalizers(), finalizerName) {
		return nil
	}

	return patchFinalizers(ctx, cl, obj.(client.Object), slices.DeleteFunc(slices.Clone(obj.GetFinalizers()), func(f string) bool {
		return f == finalizerName
	}))
}

func addFinalizerIfNotExists(ctx context.Context, cl client.Client, obj metav1.Object, finalizerName string) (bool, error) {
	if !slices.Contains(obj.GetFinalizers(), finalizerName) {
		err := patchFinalizers(ctx, cl, obj.(client.Object), append(slices.Clone(obj.GetFinalizers()), finalizerName))
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

func patchFinalizers(ctx context.Context, cl client.Client, obj client.Object, finalizers []string) error {
	base := obj.DeepCopyObject().(client.Object)
	obj.SetFinalizers(finalizers)
	return cl.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}
