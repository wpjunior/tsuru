// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"

	"github.com/tsuru/tsuru/cmd"
	"github.com/tsuru/tsuru/db/storagev2"
	"github.com/tsuru/tsuru/migration"
	servicemock "github.com/tsuru/tsuru/servicemanager/mock"
	appTypes "github.com/tsuru/tsuru/types/app"
	"github.com/tsuru/tsuru/types/secret"
	check "gopkg.in/check.v1"
)

func (s *S) TestMigrateCmdFiltersNeedTheSecretMigration(c *check.C) {
	defer func() { secretMigrationPool = "" }()
	command := &migrateCmd{}
	err := command.Flags().Parse(true, []string{"--pool", "mypool"})
	c.Assert(err, check.IsNil)
	err = command.Run(&cmd.Context{})
	c.Assert(err, check.ErrorMatches, "--pool and --team work only with --name migrate-secret-storage")

	secretMigrationPool = ""
	command = &migrateCmd{}
	err = command.Flags().Parse(true, []string{"--team", "myteam", "--name", "not-a-migration"})
	c.Assert(err, check.IsNil)
	defer func() { secretMigrationTeam = "" }()
	err = command.Run(&cmd.Context{})
	c.Assert(err, check.ErrorMatches, "--pool and --team work only with --name migrate-secret-storage")

	// with no filter, another name goes to the runner
	secretMigrationTeam = ""
	err = command.Run(&cmd.Context{})
	c.Assert(err, check.Equals, migration.ErrMigrationNotFound)
}

func (s *S) TestMigrateSecretStorageFailedWorkload(c *check.C) {
	ctx := context.Background()
	var mockService servicemock.MockService
	servicemock.SetMockService(&mockService)
	mockService.Secret.Disabled = false
	collection, err := storagev2.AppsCollection()
	c.Assert(err, check.IsNil)
	_, err = collection.InsertOne(ctx, appTypes.App{Name: "myapp", Pool: "mypool", SecretStorage: &secret.Marker{Backend: "other", Pruned: true}})
	c.Assert(err, check.IsNil)
	var buf bytes.Buffer
	err = migrateSecretStorage(ctx, &buf)
	c.Assert(err, check.ErrorMatches, "some apps or jobs did not migrate, run the migration again")
	c.Assert(buf.String(), check.Matches, `(?s)app myapp: not migrated: the values are in the secret storage "other".*\n0 migrated, 0 skipped, 0 locked, 1 failed\n.*\| mypool +\| 1 +\| 0 +\| 0 +\| 1 +\|.*`)
}

func (s *S) TestMigrateSecretStorageReport(c *check.C) {
	var mockService servicemock.MockService
	servicemock.SetMockService(&mockService)
	var buf bytes.Buffer
	err := migrateSecretStorage(context.Background(), &buf)
	c.Assert(err, check.ErrorMatches, "the secret storage is not enabled.*")

	mockService.Secret.Disabled = false
	err = migrateSecretStorage(context.Background(), &buf)
	c.Assert(err, check.IsNil)
	c.Assert(buf.String(), check.Matches, `(?s)\n0 migrated, 0 skipped, 0 locked, 0 failed\n.*Pool.*Workloads.*Not migrated.*Dual write.*Pruned.*`)
}
