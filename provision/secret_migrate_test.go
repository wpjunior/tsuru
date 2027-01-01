// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package provision_test

import (
	"context"
	"errors"

	"github.com/tsuru/config"
	"github.com/tsuru/tsuru/event"
	"github.com/tsuru/tsuru/permission"
	"github.com/tsuru/tsuru/provision"
	eventTypes "github.com/tsuru/tsuru/types/event"
	"github.com/tsuru/tsuru/types/secret"
	check "gopkg.in/check.v1"
)

func (s *S) TestSecretMigrationMigrate(c *check.C) {
	ctx := context.TODO()
	config.Set("secrets:storage", "vault")
	defer config.Unset("secrets:storage")
	allowed := event.Allowed(permission.PermAppReadEvents)
	dual := &secret.Marker{Backend: "vault"}
	pruned := &secret.Marker{Backend: "vault", Pruned: true}
	lock, err := event.NewInternal(ctx, &event.Opts{
		Target:       eventTypes.Target{Type: eventTypes.TargetTypeApp, Value: "locked"},
		InternalKind: "test",
		Allowed:      allowed,
	})
	c.Assert(err, check.IsNil)
	defer lock.Done(ctx, nil)

	tests := []struct {
		name       string
		pool, team string
		marker     *secret.Marker
		saveErr    error
		wantSaved  bool
		wantErr    string
		wantCalled bool
	}{
		{name: "other-pool", pool: "pool2", team: "team1"},
		{name: "other-team", pool: "pool1", team: "team2"},
		{name: "migrated", pool: "pool1", team: "team1", wantSaved: true, wantCalled: true},
		{name: "in-place", pool: "pool1", team: "team1", marker: dual},
		{name: "restored", pool: "pool1", team: "team1", marker: pruned, wantSaved: true, wantCalled: true},
		{name: "other-backend", pool: "pool1", team: "team1", marker: &secret.Marker{Backend: "google", Pruned: true},
			wantErr: `the values are in the secret storage "google", but secrets:storage is "vault"`},
		{name: "broken", pool: "pool1", team: "team1", saveErr: errors.New("boom"), wantErr: "boom", wantCalled: true},
		{name: "locked", pool: "pool1", team: "team1", wantErr: "event locked: .*"},
	}
	m := provision.SecretMigration{Pool: "pool1", Team: "team1"}
	for _, tt := range tests {
		called := false
		saved, err := m.Migrate(ctx, provision.SecretWorkload{
			Target:  eventTypes.Target{Type: eventTypes.TargetTypeApp, Value: tt.name},
			Allowed: allowed,
			Pool:    tt.pool,
			Team:    tt.team,
			Marker:  tt.marker,
			RewriteSecrets: func(context.Context) (*secret.Marker, error) {
				called = true
				return dual, tt.saveErr
			},
		})
		c.Check(saved, check.Equals, tt.wantSaved, check.Commentf(tt.name))
		c.Check(called, check.Equals, tt.wantCalled, check.Commentf(tt.name))
		if tt.wantErr == "" {
			c.Check(err, check.IsNil, check.Commentf(tt.name))
		} else {
			c.Check(err, check.ErrorMatches, tt.wantErr, check.Commentf(tt.name))
		}
	}
	c.Assert([]int{m.Migrated, m.Skipped, m.Locked, m.Failed}, check.DeepEquals, []int{2, 1, 1, 2})
	c.Assert(m.Pools, check.DeepEquals, map[string]provision.SecretPoolCount{
		"pool1": {Workloads: 7, NotMigrated: 3, DualWrite: 3, Pruned: 1},
		"pool2": {Workloads: 1, NotMigrated: 1},
	})

	// the event of a workload is closed, and it holds the error of the rewrite
	evts, err := event.List(ctx, &event.Filter{Target: eventTypes.Target{Type: eventTypes.TargetTypeApp, Value: "broken"}})
	c.Assert(err, check.IsNil)
	c.Assert(evts, check.HasLen, 1)
	c.Assert(evts[0].Kind.Name, check.Equals, "secret storage migration")
	c.Assert(evts[0].Running, check.Equals, false)
	c.Assert(evts[0].Error, check.Equals, "boom")
}

func (s *S) TestSecretMigrationMigratePrune(c *check.C) {
	ctx := context.TODO()
	config.Set("secrets:prune-mongodb", true)
	defer config.Unset("secrets:prune-mongodb")
	pruned := &secret.Marker{Pruned: true}
	workload := func(name string, marker *secret.Marker) provision.SecretWorkload {
		return provision.SecretWorkload{
			Target:         eventTypes.Target{Type: eventTypes.TargetTypeJob, Value: name},
			Allowed:        event.Allowed(permission.PermJobReadEvents),
			Pool:           "pool2",
			Team:           "team2",
			Marker:         marker,
			RewriteSecrets: func(context.Context) (*secret.Marker, error) { return pruned, nil },
		}
	}
	// the zero value selects every workload
	var m provision.SecretMigration
	saved, err := m.Migrate(ctx, workload("dual", &secret.Marker{}))
	c.Assert(err, check.IsNil)
	c.Assert(saved, check.Equals, true)
	saved, err = m.Migrate(ctx, workload("pruned", pruned))
	c.Assert(err, check.IsNil)
	c.Assert(saved, check.Equals, false)
	c.Assert([]int{m.Migrated, m.Skipped, m.Locked, m.Failed}, check.DeepEquals, []int{1, 1, 0, 0})
	c.Assert(m.Pools, check.DeepEquals, map[string]provision.SecretPoolCount{"pool2": {Workloads: 2, Pruned: 2}})
}
