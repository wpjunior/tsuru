// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package provision_test

import (
	"bytes"
	"context"
	"errors"
	"io"

	"github.com/tsuru/config"
	"github.com/tsuru/tsuru/event"
	"github.com/tsuru/tsuru/permission"
	"github.com/tsuru/tsuru/provision"
	eventTypes "github.com/tsuru/tsuru/types/event"
	"github.com/tsuru/tsuru/types/secret"
	check "gopkg.in/check.v1"
)

func (s *S) TestSecretMigrationOwner(c *check.C) {
	ctx := context.TODO()
	_, err := provision.NewSecretMigration("", "", io.Discard)
	c.Assert(err, check.ErrorMatches, "the secret storage is not enabled.*")
	s.mockService.Secret.Disabled = false
	config.Set("secrets:storage", "vault")
	defer config.Unset("secrets:storage")

	target := func(name string) eventTypes.Target {
		return eventTypes.Target{Type: eventTypes.TargetTypeApp, Value: name}
	}
	allowed := event.Allowed(permission.PermAppReadEvents)
	dual := &secret.Marker{Backend: "vault"}
	pruned := &secret.Marker{Backend: "vault", Pruned: true}
	saves := 0
	save := func(marker *secret.Marker, err error) func() (*secret.Marker, error) {
		return func() (*secret.Marker, error) {
			saves++
			return marker, err
		}
	}
	var buf bytes.Buffer
	m, err := provision.NewSecretMigration("pool1", "team1", &buf)
	c.Assert(err, check.IsNil)

	// the filters do not select these two
	m.Owner(ctx, target("other-pool"), allowed, "pool2", "team1", nil, save(dual, nil))
	m.Owner(ctx, target("other-team"), allowed, "pool1", "team2", nil, save(dual, nil))
	c.Assert(saves, check.Equals, 0)

	m.Owner(ctx, target("migrated"), allowed, "pool1", "team1", nil, save(dual, nil))
	c.Assert(saves, check.Equals, 1)
	m.Owner(ctx, target("done"), allowed, "pool1", "team1", dual, save(pruned, nil))
	m.Owner(ctx, target("backend"), allowed, "pool1", "team1", &secret.Marker{Backend: "google", Pruned: true}, save(dual, nil))
	c.Assert(saves, check.Equals, 1)
	m.Owner(ctx, target("broken"), allowed, "pool1", "team1", nil, save(dual, errors.New("boom")))
	c.Assert(saves, check.Equals, 2)
	evt, err := event.NewInternal(ctx, &event.Opts{Target: target("locked"), InternalKind: "test", Allowed: allowed})
	c.Assert(err, check.IsNil)
	defer evt.Done(ctx, nil)
	m.Owner(ctx, target("locked"), allowed, "pool1", "team1", nil, save(dual, nil))
	c.Assert(saves, check.Equals, 2)
	m.Owner(ctx, target("restored"), allowed, "pool1", "team1", pruned, save(dual, nil))
	c.Assert(saves, check.Equals, 3)

	c.Assert(buf.String(), check.Equals, `app migrated: migrated
app backend: failed: the values are in the secret storage "google", but secrets:storage is "vault"
app broken: failed: boom
app locked: locked by another operation
app restored: migrated
`)
	c.Assert([]int{m.Migrated, m.Skipped, m.Locked, m.Failed}, check.DeepEquals, []int{2, 1, 1, 2})
	c.Assert(m.Pools, check.DeepEquals, map[string]*provision.SecretPoolCount{
		"pool1": {Owners: 7, NotMigrated: 3, DualWrite: 3, Pruned: 1},
		"pool2": {Owners: 1, NotMigrated: 1},
	})

	// the event of a migrated owner is closed, and it holds the error of a failed one
	evts, err := event.List(ctx, &event.Filter{Target: target("broken")})
	c.Assert(err, check.IsNil)
	c.Assert(evts, check.HasLen, 1)
	c.Assert(evts[0].Kind.Name, check.Equals, "secret storage migration")
	c.Assert(evts[0].Running, check.Equals, false)
	c.Assert(evts[0].Error, check.Equals, "boom")

	// empty filters select every owner, and a prune counts as pruned
	config.Set("secrets:prune-mongodb", true)
	defer config.Unset("secrets:prune-mongodb")
	m, err = provision.NewSecretMigration("", "", io.Discard)
	c.Assert(err, check.IsNil)
	m.Owner(ctx, target("any"), allowed, "pool2", "team2", dual, save(pruned, nil))
	m.Owner(ctx, target("pruned"), allowed, "pool2", "team2", pruned, save(dual, nil))
	c.Assert(saves, check.Equals, 4)
	c.Assert([]int{m.Migrated, m.Skipped}, check.DeepEquals, []int{1, 1})
	c.Assert(m.Pools, check.DeepEquals, map[string]*provision.SecretPoolCount{"pool2": {Owners: 2, Pruned: 2}})
}
