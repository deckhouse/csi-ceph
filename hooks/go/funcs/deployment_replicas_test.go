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
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestPauseAndResumeDeployment(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	recorded := func(value string) map[string]string {
		return map[string]string{DeploymentAnnotationOriginalReplicas: value}
	}
	for _, tt := range []struct {
		name        string
		replicas    *int32
		annotations map[string]string
		pause       bool
		unrecorded  bool
		// paused and resumed are the replicas after each step.
		paused, resumed int32
		record          string
	}{
		{name: "one replica", replicas: replicas(1), pause: true, paused: 0, resumed: 1},
		{name: "default replicas", pause: true, paused: 0, resumed: 1},
		{name: "two replicas", replicas: replicas(2), pause: true, paused: 0, resumed: 2},
		{name: "scaled to zero by an administrator", replicas: replicas(0), pause: true, paused: 0, resumed: 0},
		{name: "left at zero by an earlier release", replicas: replicas(0), pause: true, unrecorded: true, paused: 0, resumed: 1},
		{name: "an unreadable record is not overwritten", replicas: replicas(0), annotations: recorded("x"), pause: true, unrecorded: true, paused: 0, resumed: 0, record: "x"},
		{name: "left at zero by an earlier run", replicas: replicas(0), annotations: recorded("2"), pause: true, paused: 0, resumed: 2},
		{name: "left at zero, nothing to migrate", replicas: replicas(0), annotations: recorded("2"), paused: 0, resumed: 2},
		{name: "scaled up by somebody since", replicas: replicas(3), annotations: recorded("2"), paused: 3, resumed: 3},
		{name: "not paused", replicas: replicas(3), paused: 3, resumed: 3},
		{name: "unreadable record", replicas: replicas(0), annotations: recorded("x"), paused: 0, resumed: 0, record: "x"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "operator", Annotations: tt.annotations},
				Spec:       appsv1.DeploymentSpec{Replicas: tt.replicas},
			}
			conflicts := 0
			cl := fake.NewClientBuilder().WithObjects(deployment).WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if conflicts++; conflicts%2 == 1 {
						return apierrors.NewConflict(schema.GroupResource{Resource: "deployments"}, obj.GetName(), errors.New("test"))
					}
					return cl.Update(ctx, obj, opts...)
				},
			}).Build()
			check := func(step string, want int32) map[string]string {
				t.Helper()
				got := &appsv1.Deployment{}
				if err := cl.Get(t.Context(), client.ObjectKeyFromObject(deployment), got); err != nil {
					t.Fatal(err)
				}
				if got.Spec.Replicas == nil || *got.Spec.Replicas != want {
					t.Errorf("%s: replicas %v, want %d", step, got.Spec.Replicas, want)
				}
				return got.Annotations
			}
			if tt.pause {
				if err := PauseDeployment(t.Context(), cl, "ns", "operator", tt.unrecorded, "test"); err != nil {
					t.Fatal(err)
				}
			}
			check("paused", tt.paused)
			for range 2 {
				if err := ResumeDeployment(t.Context(), cl, "ns", "operator", false, false, "test"); err != nil {
					t.Fatal(err)
				}
				if got := check("resumed", tt.resumed)[DeploymentAnnotationOriginalReplicas]; got != tt.record {
					t.Errorf("the record is %q, want %q", got, tt.record)
				}
			}
		})
	}
}

func TestResumeDeploymentErrors(t *testing.T) {
	cl := fake.NewClientBuilder().Build()
	if err := ResumeDeployment(t.Context(), cl, "ns", "missing", false, false, "test"); err != nil {
		t.Errorf("a missing Deployment: %v", err)
	}
	failing := interceptor.NewClient(cl, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return apierrors.NewInternalError(errors.New("test"))
		},
	})
	if err := ResumeDeployment(t.Context(), failing, "ns", "operator", false, false, "test"); !apierrors.IsInternalError(err) {
		t.Errorf("error %v, want the one of the API server", err)
	}
}
