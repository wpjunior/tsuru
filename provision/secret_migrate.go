// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package provision

import (
	"context"
	"errors"
	"fmt"

	"github.com/tsuru/config"
	"github.com/tsuru/tsuru/event"
	eventTypes "github.com/tsuru/tsuru/types/event"
	"github.com/tsuru/tsuru/types/secret"
)

// errSecretsInPlace means that the private values of an owner already are
// where the configuration asks.
var errSecretsInPlace = errors.New("the private values are already in place")

// SecretOwner is an app or a job, as the migrate-secret-storage migration
// sees it.
type SecretOwner struct {
	Target  eventTypes.Target
	Allowed eventTypes.AllowedPermission
	Pool    string
	Team    string
	Marker  *secret.Marker
	// Save loads the owner again, because it can change before the lock,
	// saves its envs, and returns its new marker.
	Save func(ctx context.Context) (*secret.Marker, error)
}

// SecretPoolCount counts the owners of one pool by the place of their
// private values.
type SecretPoolCount struct {
	Owners      int
	NotMigrated int
	DualWrite   int
	Pruned      int
}

// SecretMigration is one run of the migrate-secret-storage migration. The
// zero value migrates every owner.
type SecretMigration struct {
	// Pool and Team select the owners to migrate. An empty value selects all.
	Pool string
	Team string

	// The other fields are the result of the calls to Migrate.
	Migrated int
	Skipped  int
	Locked   int
	Failed   int
	// Pools has the state of every owner by pool, also of an owner that
	// Pool and Team do not select.
	Pools map[string]SecretPoolCount
}

// Migrate moves the private values of o to where secrets:prune-mongodb asks,
// if Pool and Team select o, and counts o. It reports whether it saved o. An
// owner that is already in place is not saved and is not an error.
func (m *SecretMigration) Migrate(ctx context.Context, o SecretOwner) (bool, error) {
	if (m.Pool != "" && m.Pool != o.Pool) || (m.Team != "" && m.Team != o.Team) {
		m.count(o.Pool, o.Marker)
		return false, nil
	}
	marker, err := migrateSecretOwner(ctx, o)
	var locked event.ErrEventLocked
	switch {
	case err == nil:
		m.Migrated++
		m.count(o.Pool, marker)
		return true, nil
	case errors.Is(err, errSecretsInPlace):
		m.Skipped++
		err = nil
	case errors.As(err, &locked):
		m.Locked++
	default:
		m.Failed++
	}
	m.count(o.Pool, o.Marker)
	return false, err
}

func (m *SecretMigration) count(pool string, marker *secret.Marker) {
	if m.Pools == nil {
		m.Pools = map[string]SecretPoolCount{}
	}
	count := m.Pools[pool]
	count.Owners++
	switch {
	case marker == nil:
		count.NotMigrated++
	case marker.Pruned:
		count.Pruned++
	default:
		count.DualWrite++
	}
	m.Pools[pool] = count
}

// migrateSecretOwner saves o under its lock and returns its new marker.
func migrateSecretOwner(ctx context.Context, o SecretOwner) (*secret.Marker, error) {
	if o.Marker != nil {
		backend, _ := config.GetString("secrets:storage")
		if o.Marker.Backend != backend {
			// only the other storage has the values of a pruned owner
			return nil, fmt.Errorf("the values are in the secret storage %q, but secrets:storage is %q", o.Marker.Backend, backend)
		}
		prune, _ := config.GetBool("secrets:prune-mongodb")
		if o.Marker.Pruned == prune {
			return nil, errSecretsInPlace
		}
	}
	// the lock of the event keeps a user write away, as in an env set
	evt, err := event.NewInternal(ctx, &event.Opts{Target: o.Target, InternalKind: "secret storage migration", Allowed: o.Allowed})
	if err != nil {
		return nil, err
	}
	marker, err := o.Save(ctx)
	// a failure to close the event leaves the lock, so it must not pass in silence
	return marker, errors.Join(err, evt.Done(ctx, err))
}
