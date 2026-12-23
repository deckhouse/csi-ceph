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

	oldApi "github.com/deckhouse/csi-ceph/hooks/go/api/v1alpha1"
	"github.com/deckhouse/csi-ceph/hooks/go/funcs"
)

var _ = registry.RegisterFunc(configResumePrometheusOperator, handlerResumePrometheusOperator)

// The hook before Helm does not fail when it cannot scale prometheus-operator up,
// and may not run again for days. This one goes on until it succeeds.
var configResumePrometheusOperator = &pkg.HookConfig{
	Schedule:     []pkg.ScheduleConfig{{Name: "resume-prometheus-operator", Crontab: "*/5 * * * *"}},
	Queue:        "modules/csi-ceph",
	AllowFailure: true,
}

func handlerResumePrometheusOperator(ctx context.Context, _ *pkg.HookInput) error {
	cl, err := funcs.NewKubeClient()
	if err != nil {
		return err
	}
	return resumeAfterMigration(ctx, cl)
}

// resumeAfterMigration leaves the Deployment to the hook before Helm while there
// are drivers to migrate: that hook may be at work right now.
func resumeAfterMigration(ctx context.Context, cl client.Client) error {
	drivers, err := driversToMigrate(ctx, cl)
	if err != nil || len(drivers.Items) != 0 {
		return err
	}
	return funcs.ResumeDeployment(ctx, cl, prometheusOperatorNamespace, prometheusOperatorDeploymentName, false, false, LogPrefix)
}

// leftAtZero tells whether an interrupted migration of a release that recorded no
// replicas may have left prometheus-operator at zero. It has to be asked before
// the migration, which marks the drivers. Without an answer the hook only warns.
func leftAtZero(ctx context.Context, cl client.Client) bool {
	drivers, err := driversToMigrate(ctx, cl)
	if err != nil || len(drivers.Items) == 0 {
		return false
	}
	_, unrecorded, err := funcs.PVBackupTraces(ctx, cl, CephCSIMigrateBackupSource)
	return err == nil && unrecorded
}

func resumePrometheusOperator(ctx context.Context, cl client.Client, unrecorded bool) error {
	// This only decides on a warning, so a failed read counts as a migration. An
	// interrupted one may have made no backup yet, but it had a driver.
	backups, _, err := funcs.PVBackupTraces(ctx, cl, CephCSIMigrateBackupSource)
	migrated := backups || err != nil
	if !migrated {
		drivers := &oldApi.CephCSIDriverList{}
		err := cl.List(ctx, drivers)
		migrated = len(drivers.Items) != 0 || err != nil && !meta.IsNoMatchError(err)
	}
	return funcs.ResumeDeployment(ctx, cl, prometheusOperatorNamespace, prometheusOperatorDeploymentName, unrecorded, migrated, LogPrefix)
}
