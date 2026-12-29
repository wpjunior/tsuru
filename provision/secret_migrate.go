// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package provision

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/tsuru/config"
	"github.com/tsuru/tsuru/event"
	"github.com/tsuru/tsuru/servicemanager"
	eventTypes "github.com/tsuru/tsuru/types/event"
	"github.com/tsuru/tsuru/types/secret"
)

// SecretPoolCount counts the apps and jobs of one pool by the place of their
// private values.
type SecretPoolCount struct {
	Owners      int
	NotMigrated int
	DualWrite   int
	Pruned      int
}

// SecretMigration is one run of the migrate-secret-storage migration. It
// counts what the run did and the state of every pool after it.
type SecretMigration struct {
	// Pool and Team select the owners to migrate. An empty value selects all.
	Pool, Team string
	Writer     io.Writer

	Migrated, Skipped, Locked, Failed int
	Pools                             map[string]*SecretPoolCount
}

func NewSecretMigration(pool, team string, w io.Writer) (*SecretMigration, error) {
	if !servicemanager.Secret.Enabled() {
		// with no storage, a save removes the marker of the owner
		return nil, errors.New("the secret storage is not enabled, set secrets:storage first")
	}
	return &SecretMigration{Pool: pool, Team: team, Writer: w, Pools: map[string]*SecretPoolCount{}}, nil
}

// SecretMigrationDone reports whether an owner with this marker already has
// its private values where secrets:prune-mongodb asks. It returns an error
// when the values are in another storage, because only that storage has them.
func SecretMigrationDone(marker *secret.Marker) (bool, error) {
	if marker == nil {
		return false, nil
	}
	backend, _ := config.GetString("secrets:storage")
	if marker.Backend != backend {
		return false, fmt.Errorf("the values are in the secret storage %q, but secrets:storage is %q", marker.Backend, backend)
	}
	prune, _ := config.GetBool("secrets:prune-mongodb")
	return marker.Pruned == prune, nil
}

// Owner migrates one app or job when the filters select it, and counts its
// state. save runs with the owner locked. It must load the owner again, save
// its envs, and return its marker.
func (m *SecretMigration) Owner(ctx context.Context, target eventTypes.Target, allowed eventTypes.AllowedPermission, pool, team string, marker *secret.Marker, save func() (*secret.Marker, error)) {
	if (m.Pool == "" || m.Pool == pool) && (m.Team == "" || m.Team == team) {
		marker = m.migrate(ctx, target, allowed, marker, save)
	}
	count := m.Pools[pool]
	if count == nil {
		count = &SecretPoolCount{}
		m.Pools[pool] = count
	}
	count.Owners++
	switch {
	case marker == nil:
		count.NotMigrated++
	case marker.Pruned:
		count.Pruned++
	default:
		count.DualWrite++
	}
}

// migrate returns the marker of the owner after the migration.
func (m *SecretMigration) migrate(ctx context.Context, target eventTypes.Target, allowed eventTypes.AllowedPermission, marker *secret.Marker, save func() (*secret.Marker, error)) *secret.Marker {
	done, err := SecretMigrationDone(marker)
	if done {
		m.Skipped++
		return marker
	}
	if err == nil {
		var evt *event.Event
		// the lock of the event keeps a user write away, as in an env set
		evt, err = event.NewInternal(ctx, &event.Opts{Target: target, InternalKind: "secret storage migration", Allowed: allowed})
		if _, locked := err.(event.ErrEventLocked); locked {
			m.Locked++
			fmt.Fprintf(m.Writer, "%s %s: locked by another operation\n", target.Type, target.Value)
			return marker
		}
		if err == nil {
			var saved *secret.Marker
			saved, err = save()
			evt.Done(ctx, err)
			if err == nil {
				m.Migrated++
				fmt.Fprintf(m.Writer, "%s %s: migrated\n", target.Type, target.Value)
				return saved
			}
		}
	}
	m.Failed++
	fmt.Fprintf(m.Writer, "%s %s: failed: %s\n", target.Type, target.Value, err)
	return marker
}
