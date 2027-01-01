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

// SecretWorkloads returns every job, as the migrate-secret-storage migration
// sees it.
func SecretWorkloads(ctx context.Context) ([]provision.SecretWorkload, error) {
	svc := &jobService{}
	jobs, err := svc.List(ctx, nil)
	if err != nil {
		return nil, err
	}
	workloads := make([]provision.SecretWorkload, len(jobs))
	for i, j := range jobs {
		workloads[i] = provision.SecretWorkload{
			Target:  eventTypes.Target{Type: eventTypes.TargetTypeJob, Value: j.Name},
			Allowed: event.Allowed(permission.PermJobReadEvents, permission.Context(permTypes.CtxJob, j.Name)),
			Pool:    j.Pool,
			Team:    j.TeamOwner,
			Marker:  j.SecretStorage,
			RewriteSecrets: func(ctx context.Context) (*secret.Marker, error) {
				job, err := svc.GetByName(ctx, j.Name)
				if err != nil {
					return nil, err
				}
				err = loadJobSecrets(ctx, job)
				if err != nil {
					return nil, err
				}
				err = saveJobEnvField(ctx, job, provision.EnvsField, nil)
				return job.SecretStorage, err
			},
		}
	}
	return workloads, nil
}
