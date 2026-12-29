// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"

	"github.com/tsuru/tsuru/cmd"
	servicemock "github.com/tsuru/tsuru/servicemanager/mock"
	check "gopkg.in/check.v1"
)

func (s *S) TestMigrateCmdFiltersNeedTheSecretMigration(c *check.C) {
	defer func() { secretMigrationPool = "" }()
	command := &migrateCmd{}
	err := command.Flags().Parse(true, []string{"--pool", "mypool"})
	c.Assert(err, check.IsNil)
	err = command.Run(&cmd.Context{})
	c.Assert(err, check.ErrorMatches, "--pool and --team work only with --name migrate-secret-storage")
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
	c.Assert(buf.String(), check.Matches, `(?s)\n0 migrated, 0 skipped, 0 locked, 0 failed\n.*Pool.*Owners.*Not migrated.*Dual write.*Pruned.*`)
}
