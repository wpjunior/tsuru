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

// MigrateSecretStorage saves again the envs of the apps that m selects. The
// save moves their private values to where secrets:prune-mongodb asks.
func MigrateSecretStorage(ctx context.Context, m *provision.SecretMigration) error {
	apps, err := List(ctx, nil)
	if err != nil {
		return err
	}
	for _, a := range apps {
		target := eventTypes.Target{Type: eventTypes.TargetTypeApp, Value: a.Name}
		allowed := event.Allowed(permission.PermAppReadEvents, permission.Context(permTypes.CtxApp, a.Name))
		m.Owner(ctx, target, allowed, a.Pool, a.TeamOwner, a.SecretStorage, func() (*secret.Marker, error) {
			// the app can change before the lock, so load it again
			app, err := GetByName(ctx, a.Name)
			if err != nil {
				return nil, err
			}
			if done, err := provision.SecretMigrationDone(app.SecretStorage); done || err != nil {
				return app.SecretStorage, err
			}
			err = loadAppSecrets(ctx, app)
			if err != nil {
				return nil, err
			}
			err = saveAppEnvs(ctx, app)
			return app.SecretStorage, err
		})
	}
	return nil
}
