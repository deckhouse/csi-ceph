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
	"fmt"

	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/storageclass"
)

// msgReconciled is the default success message of a reconcile pass that had
// nothing more specific to report.
const msgReconciled = "Successfully reconciled"

// engineResult turns the outcome of one shared-engine call (storageclass or
// snapshotclass; both share the same Outcome type) into the
// (shouldRequeue, msg, err) triple RunStorageClassEventReconcile returns.
//
// An error is always retried. An outcome that waits for another object — a
// deletion held by a foreign finalizer, a create race, an absent optional
// CRD — is reported as a *dependencyError, so a live CephStorageClass's Ready
// condition says WaitingForDependency rather than ReconcileFailed, and is
// retried. inuse.Error surfaces through the returned err unchanged: it already
// carries its own Reason (InUse) and is detected by inuse.IsInUse for the
// caller's requeue interval.
func engineResult(kind, name string, outcome storageclass.Outcome, err error) (bool, string, error) {
	if err != nil {
		err = fmt.Errorf("unable to reconcile the %s %s: %w", kind, name, err)
		return true, err.Error(), err
	}
	if outcome.Reason() == conditions.ReasonWaitingForDependency {
		waiting := &dependencyError{msg: fmt.Sprintf("the %s %s: %s", kind, name, outcome)}
		return true, waiting.Error(), waiting
	}

	switch outcome {
	case storageclass.Created:
		return false, "Successfully created", nil
	case storageclass.Updated, storageclass.Recreated:
		return false, "Successfully updated", nil
	}
	return false, msgReconciled, nil
}
