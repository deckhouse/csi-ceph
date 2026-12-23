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
	"fmt"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// DeploymentAnnotationOriginalReplicas keeps the replicas of a Deployment while
// the migration has it at zero. Zero without it is the choice of somebody else.
const DeploymentAnnotationOriginalReplicas = "storage.deckhouse.io/ceph-migration-original-replicas"

// PauseDeployment scales the Deployment to zero, in one write with the record
// ResumeDeployment needs. When it is at zero without the record, unrecorded says
// that an interrupted migration of an earlier release has scaled it down: that
// release scaled it up to one in the end, and so does ResumeDeployment then.
func PauseDeployment(ctx context.Context, cl client.Client, namespace, name string, unrecorded bool, logPrefix string) error {
	return updateDeployment(ctx, cl, namespace, name, func(deployment *appsv1.Deployment) bool {
		replicas := int32(1)
		if deployment.Spec.Replicas != nil {
			replicas = *deployment.Spec.Replicas
		}
		if replicas == 0 {
			if _, recorded := deployment.Annotations[DeploymentAnnotationOriginalReplicas]; recorded || !unrecorded {
				return false
			}
			fmt.Printf("[%s]: Deployment %s/%s was left at zero replicas by an interrupted migration of an earlier release, it will get one\n", logPrefix, namespace, name)
			replicas = 1
		}
		fmt.Printf("[%s]: Scaling Deployment %s/%s from %d replicas to zero\n", logPrefix, namespace, name, replicas)
		if deployment.Annotations == nil {
			deployment.Annotations = map[string]string{}
		}
		deployment.Annotations[DeploymentAnnotationOriginalReplicas] = strconv.Itoa(int(replicas))
		deployment.Spec.Replicas = new(int32)
		return true
	})
}

// ResumeDeployment undoes PauseDeployment, also one of an earlier run, and does
// nothing when there is nothing to undo. Zero replicas nobody has recorded
// become one with unrecorded, see PauseDeployment, and a warning with migrated.
func ResumeDeployment(ctx context.Context, cl client.Client, namespace, name string, unrecorded, migrated bool, logPrefix string) error {
	return updateDeployment(ctx, cl, namespace, name, func(deployment *appsv1.Deployment) bool {
		recorded, paused := deployment.Annotations[DeploymentAnnotationOriginalReplicas]
		if !paused {
			zero := deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == 0
			if zero && unrecorded {
				fmt.Printf("[%s]: Scaling Deployment %s/%s to one replica, an earlier release has left it at zero\n", logPrefix, namespace, name)
				*deployment.Spec.Replicas = 1
				return true
			}
			if zero && migrated {
				fmt.Printf("[%s]: WARNING: Deployment %s/%s is at zero replicas, and an earlier migration may have left it so. If it was not scaled down on purpose, run: %s\n", logPrefix, namespace, name, ScaleUpCommand(namespace, name))
			}
			return false
		}
		original, err := strconv.ParseInt(recorded, 10, 32)
		if err != nil || original <= 0 {
			fmt.Printf("[%s]: WARNING: Deployment %s/%s has %s=%q, remove the annotation and run: %s\n", logPrefix, namespace, name, DeploymentAnnotationOriginalReplicas, recorded, ScaleUpCommand(namespace, name))
			return false
		}
		if deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == 0 {
			fmt.Printf("[%s]: Scaling Deployment %s/%s back to %d replicas\n", logPrefix, namespace, name, original)
			replicas := int32(original)
			deployment.Spec.Replicas = &replicas
		}
		delete(deployment.Annotations, DeploymentAnnotationOriginalReplicas)
		return true
	})
}

// ScaleUpCommand is what an administrator runs when the hook cannot scale up.
func ScaleUpCommand(namespace, name string) string {
	return fmt.Sprintf("kubectl -n %s scale deployment %s --replicas=1", namespace, name)
}

// DeploymentBackoff takes about four seconds in total. It is a variable for the
// tests.
var DeploymentBackoff = wait.Backoff{Steps: 5, Duration: 100 * time.Millisecond, Factor: 3}

// refused tells that the same request will not pass a moment later.
func refused(err error) bool {
	return apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err)
}

func updateDeployment(ctx context.Context, cl client.Client, namespace, name string, change func(*appsv1.Deployment) bool) error {
	err := retry.OnError(DeploymentBackoff, func(err error) bool { return ctx.Err() == nil && !refused(err) }, func() error {
		deployment := &appsv1.Deployment{}
		err := cl.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, deployment)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil || !change(deployment) {
			return err
		}
		return cl.Update(ctx, deployment)
	})
	if err != nil {
		return fmt.Errorf("scale Deployment %s/%s: %w", namespace, name, err)
	}
	return nil
}
