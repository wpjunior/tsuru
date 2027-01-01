// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package app

import (
	"context"

	"github.com/tsuru/tsuru/event"
	"github.com/tsuru/tsuru/permission"
	"github.com/tsuru/tsuru/provision"
	eventTypes "github.com/tsuru/tsuru/types/event"
	permTypes "github.com/tsuru/tsuru/types/permission"
	"github.com/tsuru/tsuru/types/secret"
)

// SecretWorkloads returns every app, as the migrate-secret-storage migration
// sees it.
func SecretWorkloads(ctx context.Context) ([]provision.SecretWorkload, error) {
	apps, err := List(ctx, nil)
	if err != nil {
		return nil, err
	}
	workloads := make([]provision.SecretWorkload, len(apps))
	for i, a := range apps {
		workloads[i] = provision.SecretWorkload{
			Target:  eventTypes.Target{Type: eventTypes.TargetTypeApp, Value: a.Name},
			Allowed: event.Allowed(permission.PermAppReadEvents, permission.Context(permTypes.CtxApp, a.Name)),
			Pool:    a.Pool,
			Team:    a.TeamOwner,
			Marker:  a.SecretStorage,
			RewriteSecrets: func(ctx context.Context) (*secret.Marker, error) {
				app, err := GetByName(ctx, a.Name)
				if err != nil {
					return nil, err
				}
				err = loadAppSecrets(ctx, app)
				if err != nil {
					return nil, err
				}
				err = saveAppEnvs(ctx, app)
				return app.SecretStorage, err
			},
		}
	}
	return workloads, nil
}
