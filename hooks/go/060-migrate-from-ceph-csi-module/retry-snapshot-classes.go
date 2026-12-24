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

package hooks_common

import (
	"context"

	"github.com/deckhouse/module-sdk/pkg"
	"github.com/deckhouse/module-sdk/pkg/registry"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/csi-ceph/hooks/go/funcs"
)

var _ = registry.RegisterFunc(configRetrySnapshotClasses, handlerRetrySnapshotClasses)

// The hook before Helm leaves the VolumeSnapshotClasses for later when it cannot
// read the connections without the conversion webhook, and does not run again by
// itself. The queue is not the main one, and a failure waits for the next tick,
// so that this hook never holds up the module.
var configRetrySnapshotClasses = &pkg.HookConfig{
	Schedule:     []pkg.ScheduleConfig{{Name: "retry-snapshot-classes", Crontab: "*/5 * * * *"}},
	Queue:        "modules/csi-ceph",
	AllowFailure: true,
}

func handlerRetrySnapshotClasses(ctx context.Context, _ *pkg.HookInput) error {
	cl, err := funcs.NewKubeClient()
	if err != nil {
		return err
	}
	return retrySnapshotClasses(ctx, cl)
}

// retrySnapshotClasses costs one list, and one more on a cluster that has
// migrated classes, when there is nothing to migrate. It never touches
// PersistentVolumes.
func retrySnapshotClasses(ctx context.Context, cl client.Client) error {
	err := funcs.MigrateVSClassesAndVSContentsToNewSecret(ctx, cl, CephCSIMigratedLabel, CephCSISecretPrefix, CSICephSecretPrefix, LogPrefix)
	if meta.IsNoMatchError(err) {
		return nil
	}
	return err
}
