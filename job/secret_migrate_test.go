// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package job

import (
	"context"
	"io"

	"github.com/tsuru/config"
	"github.com/tsuru/tsuru/provision"
	bindTypes "github.com/tsuru/tsuru/types/bind"
	"github.com/tsuru/tsuru/types/secret"
	check "gopkg.in/check.v1"
)

func (s *S) TestMigrateSecretStorage(c *check.C) {
	ctx := context.TODO()
	j := s.newSecretStorageJob(c)
	s.mockService.Secret.Disabled = true
	err := SetEnvs(ctx, j, bindTypes.SetEnvArgs{Envs: []bindTypes.EnvVar{{Name: "PRIV", Value: "s3cret"}}})
	c.Assert(err, check.IsNil)
	c.Assert(s.getJob(c).SecretStorage, check.IsNil)
	s.mockService.Secret.Disabled = false
	run := func(pool, team string) *provision.SecretMigration {
		m, err := provision.NewSecretMigration(pool, team, io.Discard)
		c.Assert(err, check.IsNil)
		c.Assert(MigrateSecretStorage(ctx, m), check.IsNil)
		return m
	}

	m := run("other-pool", "")
	c.Assert(m.Migrated, check.Equals, 0)
	c.Assert(s.getJob(c).SecretStorage, check.IsNil)

	config.Set("secrets:prune-mongodb", true)
	defer config.Unset("secrets:prune-mongodb")
	m = run(s.Pool, s.team.Name)
	c.Assert(m.Migrated, check.Equals, 1)
	c.Assert(m.Pools[s.Pool], check.DeepEquals, &provision.SecretPoolCount{Owners: 1, Pruned: 1})
	j = s.getJob(c)
	c.Assert(j.SecretStorage, check.DeepEquals, &secret.Marker{Pruned: true})
	c.Assert(j.Spec.Envs[0].Value, check.Equals, "")
	values, err := s.mockService.Secret.Get(ctx, "jobs/myjob")
	c.Assert(err, check.IsNil)
	c.Assert(values, check.DeepEquals, secret.Values{"PRIV": "s3cret"})

	c.Assert(run("", "").Skipped, check.Equals, 1)
}
