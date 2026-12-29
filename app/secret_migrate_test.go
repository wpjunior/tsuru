// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package app

import (
	"bytes"
	"context"
	"io"

	"github.com/tsuru/config"
	"github.com/tsuru/tsuru/db/storagev2"
	"github.com/tsuru/tsuru/event"
	"github.com/tsuru/tsuru/permission"
	"github.com/tsuru/tsuru/provision"
	appTypes "github.com/tsuru/tsuru/types/app"
	bindTypes "github.com/tsuru/tsuru/types/bind"
	eventTypes "github.com/tsuru/tsuru/types/event"
	"github.com/tsuru/tsuru/types/secret"
	mongoBSON "go.mongodb.org/mongo-driver/bson"
	check "gopkg.in/check.v1"
)

func (s *S) TestMigrateSecretStorage(c *check.C) {
	ctx := context.Background()
	a := appTypes.App{Name: "myapp", TeamOwner: s.team.Name}
	err := CreateApp(ctx, &a, s.user)
	c.Assert(err, check.IsNil)
	dbApp, err := GetByName(ctx, a.Name)
	c.Assert(err, check.IsNil)
	err = SetEnvs(ctx, dbApp, bindTypes.SetEnvArgs{Envs: []bindTypes.EnvVar{{Name: "PRIV", Value: "s3cret"}}})
	c.Assert(err, check.IsNil)

	_, err = provision.NewSecretMigration("", "", io.Discard)
	c.Assert(err, check.ErrorMatches, "the secret storage is not enabled.*")
	s.mockService.Secret.Disabled = false
	run := func(pool, team string) (*provision.SecretMigration, *appTypes.App) {
		m, err := provision.NewSecretMigration(pool, team, io.Discard)
		c.Assert(err, check.IsNil)
		c.Assert(MigrateSecretStorage(ctx, m), check.IsNil)
		dbApp, err := GetByName(ctx, a.Name)
		c.Assert(err, check.IsNil)
		return m, dbApp
	}

	// the filters select no app
	for _, filter := range [][2]string{{"other-pool", ""}, {"", "other-team"}, {dbApp.Pool, "other-team"}} {
		m, dbApp := run(filter[0], filter[1])
		c.Assert(m.Migrated+m.Skipped, check.Equals, 0)
		c.Assert(dbApp.SecretStorage, check.IsNil)
		c.Assert(m.Pools[dbApp.Pool], check.DeepEquals, &provision.SecretPoolCount{Owners: 1, NotMigrated: 1})
	}

	// a locked app stays for the next run
	evt, err := event.NewInternal(ctx, &event.Opts{
		Target:       eventTypes.Target{Type: eventTypes.TargetTypeApp, Value: a.Name},
		InternalKind: "test",
		Allowed:      event.Allowed(permission.PermAppReadEvents),
	})
	c.Assert(err, check.IsNil)
	m, dbApp := run("", "")
	c.Assert(m.Locked, check.Equals, 1)
	c.Assert(dbApp.SecretStorage, check.IsNil)
	c.Assert(evt.Done(ctx, nil), check.IsNil)

	// the first migration is a dual write
	m, dbApp = run(dbApp.Pool, s.team.Name)
	c.Assert(m.Migrated, check.Equals, 1)
	c.Assert(dbApp.SecretStorage, check.DeepEquals, &secret.Marker{})
	c.Assert(dbApp.Env["PRIV"].Value, check.Equals, "s3cret")
	c.Assert(m.Pools[dbApp.Pool], check.DeepEquals, &provision.SecretPoolCount{Owners: 1, DualWrite: 1})
	values, err := s.mockService.Secret.Get(ctx, "apps/myapp")
	c.Assert(err, check.IsNil)
	c.Assert(values["PRIV"], check.Equals, "s3cret")

	// an app in the target state is skipped
	m, _ = run("", "")
	c.Assert(m.Skipped, check.Equals, 1)
	c.Assert(m.Migrated, check.Equals, 0)

	config.Set("secrets:prune-mongodb", true)
	defer config.Unset("secrets:prune-mongodb")
	m, dbApp = run("", "")
	c.Assert(m.Migrated, check.Equals, 1)
	c.Assert(dbApp.SecretStorage, check.DeepEquals, &secret.Marker{Pruned: true})
	c.Assert(dbApp.Env["PRIV"].Value, check.Equals, "")
	c.Assert(m.Pools[dbApp.Pool], check.DeepEquals, &provision.SecretPoolCount{Owners: 1, Pruned: 1})

	// the way back from a prune
	config.Set("secrets:prune-mongodb", false)
	m, dbApp = run("", "")
	c.Assert(m.Migrated, check.Equals, 1)
	c.Assert(dbApp.SecretStorage, check.DeepEquals, &secret.Marker{})
	c.Assert(dbApp.Env["PRIV"].Value, check.Equals, "s3cret")
}

func (s *S) TestMigrateSecretStorageContinuesAfterFailure(c *check.C) {
	ctx := context.Background()
	for _, name := range []string{"app1", "app2"} {
		err := CreateApp(ctx, &appTypes.App{Name: name, TeamOwner: s.team.Name}, s.user)
		c.Assert(err, check.IsNil)
	}
	collection, err := storagev2.AppsCollection()
	c.Assert(err, check.IsNil)
	_, err = collection.UpdateOne(ctx, mongoBSON.M{"name": "app1"}, mongoBSON.M{"$set": mongoBSON.M{"secretstorage": secret.Marker{Backend: "other", Pruned: true}}})
	c.Assert(err, check.IsNil)
	s.mockService.Secret.Disabled = false

	var buf bytes.Buffer
	m, err := provision.NewSecretMigration("", "", &buf)
	c.Assert(err, check.IsNil)
	c.Assert(MigrateSecretStorage(ctx, m), check.IsNil)
	c.Assert(m.Failed, check.Equals, 1)
	c.Assert(m.Migrated, check.Equals, 1)
	c.Assert(buf.String(), check.Equals, `app app1: failed: the values are in the secret storage "other", but secrets:storage is ""`+"\napp app2: migrated\n")
	app2, err := GetByName(ctx, "app2")
	c.Assert(err, check.IsNil)
	c.Assert(app2.SecretStorage, check.NotNil)
}
