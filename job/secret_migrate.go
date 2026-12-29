// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package job

import (
	"context"

	"github.com/tsuru/tsuru/event"
	"github.com/tsuru/tsuru/permission"
	"github.com/tsuru/tsuru/provision"
	eventTypes "github.com/tsuru/tsuru/types/event"
	permTypes "github.com/tsuru/tsuru/types/permission"
	"github.com/tsuru/tsuru/types/secret"
)

// MigrateSecretStorage saves again the envs of the jobs that m selects. The
// save moves their private values to where secrets:prune-mongodb asks.
func MigrateSecretStorage(ctx context.Context, m *provision.SecretMigration) error {
	svc := &jobService{}
	jobs, err := svc.List(ctx, nil)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		target := eventTypes.Target{Type: eventTypes.TargetTypeJob, Value: j.Name}
		allowed := event.Allowed(permission.PermJobReadEvents, permission.Context(permTypes.CtxJob, j.Name))
		m.Owner(ctx, target, allowed, j.Pool, j.TeamOwner, j.SecretStorage, func() (*secret.Marker, error) {
			// the job can change before the lock, so load it again
			job, err := svc.GetByName(ctx, j.Name)
			if err != nil {
				return nil, err
			}
			if done, err := provision.SecretMigrationDone(job.SecretStorage); done || err != nil {
				return job.SecretStorage, err
			}
			err = loadJobSecrets(ctx, job)
			if err != nil {
				return nil, err
			}
			err = saveJobEnvField(ctx, job, provision.EnvsField, nil)
			return job.SecretStorage, err
		})
	}
	return nil
}
