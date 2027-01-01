// Copyright 2015 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"slices"
	"strconv"

	"github.com/tsuru/config"
	"github.com/tsuru/gnuflag"
	"github.com/tsuru/tablecli"
	"github.com/tsuru/tsuru/app"
	"github.com/tsuru/tsuru/cmd"
	"github.com/tsuru/tsuru/job"
	"github.com/tsuru/tsuru/migration"
	"github.com/tsuru/tsuru/provision"
	kubeMigrate "github.com/tsuru/tsuru/provision/kubernetes/migrate"
	"github.com/tsuru/tsuru/servicemanager"
)

const (
	nativeSchemeName       = "native"
	defaultProvisionerName = "docker"
	secretMigrationName    = "migrate-secret-storage"
)

// The migrate command sets these filters, and the secret migration reads
// them, because a migration function takes no arguments.
var secretMigrationPool, secretMigrationTeam string

func init() {
	err := migration.Register("migrate-docker-images", migrateImages)
	if err != nil {
		log.Fatalf("unable to register migration: %s", err)
	}
	err = migration.Register("migrate-apps-kubernetes-crd", kubeMigrate.MigrateAppsCRDs)
	if err != nil {
		log.Fatalf("unable to register migration: %s", err)
	}
	err = migration.RegisterRepeatable(secretMigrationName, func() error {
		return migrateSecretStorage(context.Background(), os.Stdout)
	})
	if err != nil {
		log.Fatalf("unable to register migration: %s", err)
	}
}

func getProvisioner() (string, error) {
	provisioner, err := config.GetString("provisioner")
	if provisioner == "" {
		provisioner = defaultProvisionerName
	}
	return provisioner, err
}

type migrationListCmd struct{}

func (*migrationListCmd) Info() *cmd.Info {
	return &cmd.Info{
		Name:  "migrate-list",
		Usage: "migrate-list",
		Desc:  "List available migration scripts from previous versions of tsurud",
	}
}

func (*migrationListCmd) Run(c *cmd.Context) error {
	migrations, err := migration.List(context.Background())
	if err != nil {
		return err
	}
	tbl := tablecli.NewTable()
	tbl.Headers = tablecli.Row{"Name", "Mandatory?", "Executed?"}
	for _, m := range migrations {
		tbl.AddRow(tablecli.Row{m.Name, strconv.FormatBool(!m.Optional), strconv.FormatBool(m.Ran)})
	}
	fmt.Fprint(c.Stdout, tbl.String())
	return nil
}

type migrateCmd struct {
	fs    *gnuflag.FlagSet
	dry   bool
	force bool
	name  string
}

func (*migrateCmd) Info() *cmd.Info {
	return &cmd.Info{
		Name:  "migrate",
		Usage: "migrate [-n/--dry] [-f/--force] [--name name] [--pool pool] [--team team]",
		Desc: `Runs migrations from previous versions of tsurud. Only mandatory migrations
will be executed by default. To execute an optional migration the --name flag
must be informed.

The migrate-secret-storage migration moves the private environment variables
of apps and jobs to where secrets:storage and secrets:prune-mongodb ask. It
can run many times. The --pool and --team flags limit it to the apps and jobs
of one pool or one team.`,
	}
}

func (c *migrateCmd) Run(cmdContext *cmd.Context) error {
	if (secretMigrationPool != "" || secretMigrationTeam != "") && c.name != secretMigrationName {
		return fmt.Errorf("--pool and --team work only with --name %s", secretMigrationName)
	}
	return migration.Run(context.Background(), migration.RunArgs{
		Writer: cmdContext.Stdout,
		Dry:    c.dry,
		Name:   c.name,
		Force:  c.force,
	})
}

func (c *migrateCmd) Flags() *gnuflag.FlagSet {
	if c.fs == nil {
		c.fs = gnuflag.NewFlagSet("migrate", gnuflag.ExitOnError)
		dryMsg := "Do not run migrations, just print what would run"
		c.fs.BoolVar(&c.dry, "dry", false, dryMsg)
		c.fs.BoolVar(&c.dry, "n", false, dryMsg)
		forceMsg := "Force the execution of an already executed optional migration"
		c.fs.BoolVar(&c.force, "force", false, forceMsg)
		c.fs.BoolVar(&c.force, "f", false, forceMsg)
		c.fs.StringVar(&c.name, "name", "", "The name of an optional migration to run")
		c.fs.StringVar(&secretMigrationPool, "pool", "", "Migrate only the apps and jobs of this pool, with --name "+secretMigrationName)
		c.fs.StringVar(&secretMigrationTeam, "team", "", "Migrate only the apps and jobs of this team, with --name "+secretMigrationName)
	}
	return c.fs
}

func migrateImages() error {
	provisioner, _ := getProvisioner()
	if provisioner == defaultProvisionerName {
		p, err := provision.Get(provisioner)
		if err != nil {
			return err
		}
		err = p.(provision.InitializableProvisioner).Initialize()
		if err != nil {
			return err
		}
		return nil
	}
	return nil
}

func migrateSecretStorage(ctx context.Context, w io.Writer) error {
	if !servicemanager.Secret.Enabled() {
		// with no storage, a save removes the marker of the workload
		return errors.New("the secret storage is not enabled, set secrets:storage first")
	}
	apps, err := app.SecretWorkloads(ctx)
	if err != nil {
		return err
	}
	jobs, err := job.SecretWorkloads(ctx)
	if err != nil {
		return err
	}
	m := provision.SecretMigration{Pool: secretMigrationPool, Team: secretMigrationTeam}
	for _, o := range append(apps, jobs...) {
		saved, err := m.Migrate(ctx, o)
		if err != nil {
			fmt.Fprintf(w, "%s %s: not migrated: %s\n", o.Target.Type, o.Target.Value, err)
		} else if saved {
			fmt.Fprintf(w, "%s %s: migrated\n", o.Target.Type, o.Target.Value)
		}
	}
	fmt.Fprintf(w, "\n%d migrated, %d skipped, %d locked, %d failed\n", m.Migrated, m.Skipped, m.Locked, m.Failed)
	tbl := tablecli.NewTable()
	tbl.Headers = tablecli.Row{"Pool", "Workloads", "Not migrated", "Dual write", "Pruned"}
	for _, pool := range slices.Sorted(maps.Keys(m.Pools)) {
		count := m.Pools[pool]
		tbl.AddRow(tablecli.Row{pool, strconv.Itoa(count.Workloads), strconv.Itoa(count.NotMigrated), strconv.Itoa(count.DualWrite), strconv.Itoa(count.Pruned)})
	}
	fmt.Fprint(w, tbl.String())
	if m.Locked+m.Failed > 0 {
		return errors.New("some apps or jobs did not migrate, run the migration again")
	}
	return nil
}
