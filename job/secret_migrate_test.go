// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package job

import (
	"context"

	"github.com/tsuru/config"
	"github.com/tsuru/tsuru/provision"
	bindTypes "github.com/tsuru/tsuru/types/bind"
	eventTypes "github.com/tsuru/tsuru/types/event"
	jobTypes "github.com/tsuru/tsuru/types/job"
	"github.com/tsuru/tsuru/types/secret"
	check "gopkg.in/check.v1"
)

func (s *S) TestSecretWorkloads(c *check.C) {
	ctx := context.TODO()
	j := s.newSecretStorageJob(c)
	s.mockService.Secret.Disabled = true
	err := SetEnvs(ctx, j, bindTypes.SetEnvArgs{Envs: []bindTypes.EnvVar{{Name: "PRIV", Value: "s3cret"}}})
	c.Assert(err, check.IsNil)
	s.mockService.Secret.Disabled = false
	config.Set("secrets:prune-mongodb", true)
	defer config.Unset("secrets:prune-mongodb")

	workloads, err := SecretWorkloads(ctx)
	c.Assert(err, check.IsNil)
	c.Assert(workloads, check.HasLen, 1)
	c.Assert(workloads[0].Target, check.Equals, eventTypes.Target{Type: eventTypes.TargetTypeJob, Value: "myjob"})
	c.Assert(workloads[0].Pool, check.Equals, s.Pool)
	c.Assert(workloads[0].Team, check.Equals, s.team.Name)
	c.Assert(workloads[0].Marker, check.IsNil)

	var m provision.SecretMigration
	saved, err := m.Migrate(ctx, workloads[0])
	c.Assert(err, check.IsNil)
	c.Assert(saved, check.Equals, true)
	j = s.getJob(c)
	c.Assert(j.SecretStorage, check.DeepEquals, &secret.Marker{Pruned: true})
	c.Assert(j.Spec.Envs[0].Value, check.Equals, "")
	values, err := s.mockService.Secret.Get(ctx, "jobs/myjob")
	c.Assert(err, check.IsNil)
	c.Assert(values, check.DeepEquals, secret.Values{"PRIV": "s3cret"})

	workloads, err = SecretWorkloads(ctx)
	c.Assert(err, check.IsNil)
	c.Assert(workloads[0].Marker, check.DeepEquals, j.SecretStorage)

	// the rewrite of a removed job fails
	c.Assert((&jobService{}).RemoveJob(ctx, j), check.IsNil)
	_, err = workloads[0].RewriteSecrets(ctx)
	c.Assert(err, check.Equals, jobTypes.ErrJobNotFound)
}
