// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package app

import (
	"context"

	"github.com/tsuru/config"
	"github.com/tsuru/tsuru/db/storagev2"
	"github.com/tsuru/tsuru/provision"
	appTypes "github.com/tsuru/tsuru/types/app"
	bindTypes "github.com/tsuru/tsuru/types/bind"
	eventTypes "github.com/tsuru/tsuru/types/event"
	"github.com/tsuru/tsuru/types/secret"
	mongoBSON "go.mongodb.org/mongo-driver/bson"
	check "gopkg.in/check.v1"
)

func (s *S) TestSecretWorkloads(c *check.C) {
	ctx := context.Background()
	a := appTypes.App{Name: "myapp", TeamOwner: s.team.Name}
	err := CreateApp(ctx, &a, s.user)
	c.Assert(err, check.IsNil)
	dbApp, err := GetByName(ctx, a.Name)
	c.Assert(err, check.IsNil)
	err = SetEnvs(ctx, dbApp, bindTypes.SetEnvArgs{Envs: []bindTypes.EnvVar{{Name: "PRIV", Value: "s3cret"}}})
	c.Assert(err, check.IsNil)
	s.mockService.Secret.Disabled = false

	workloads, err := SecretWorkloads(ctx)
	c.Assert(err, check.IsNil)
	c.Assert(workloads, check.HasLen, 1)
	c.Assert(workloads[0].Target, check.Equals, eventTypes.Target{Type: eventTypes.TargetTypeApp, Value: "myapp"})
	c.Assert(workloads[0].Pool, check.Equals, dbApp.Pool)
	c.Assert(workloads[0].Team, check.Equals, s.team.Name)
	c.Assert(workloads[0].Marker, check.IsNil)

	// the first rewrite is a dual write
	marker, err := workloads[0].RewriteSecrets(ctx)
	c.Assert(err, check.IsNil)
	c.Assert(marker, check.DeepEquals, &secret.Marker{})
	values, err := s.mockService.Secret.Get(ctx, "apps/myapp")
	c.Assert(err, check.IsNil)
	c.Assert(values["PRIV"], check.Equals, "s3cret")
	dbApp, err = GetByName(ctx, a.Name)
	c.Assert(err, check.IsNil)
	c.Assert(dbApp.SecretStorage, check.DeepEquals, marker)
	c.Assert(dbApp.Env["PRIV"].Value, check.Equals, "s3cret")

	// the migration prunes the app, and then brings the values back
	config.Set("secrets:prune-mongodb", true)
	defer config.Unset("secrets:prune-mongodb")
	for _, prune := range []bool{true, false} {
		config.Set("secrets:prune-mongodb", prune)
		workloads, err = SecretWorkloads(ctx)
		c.Assert(err, check.IsNil)
		c.Assert(workloads[0].Marker, check.DeepEquals, &secret.Marker{Pruned: !prune})
		var m provision.SecretMigration
		saved, err := m.Migrate(ctx, workloads[0])
		c.Assert(err, check.IsNil)
		c.Assert(saved, check.Equals, true)
		dbApp, err = GetByName(ctx, a.Name)
		c.Assert(err, check.IsNil)
		c.Assert(dbApp.SecretStorage, check.DeepEquals, &secret.Marker{Pruned: prune})
		want := "s3cret"
		if prune {
			want = ""
		}
		c.Assert(dbApp.Env["PRIV"].Value, check.Equals, want)
	}

	// the rewrite of a removed app fails
	collection, err := storagev2.AppsCollection()
	c.Assert(err, check.IsNil)
	_, err = collection.DeleteOne(ctx, mongoBSON.M{"name": a.Name})
	c.Assert(err, check.IsNil)
	_, err = workloads[0].RewriteSecrets(ctx)
	c.Assert(err, check.Equals, appTypes.ErrAppNotFound)
}
