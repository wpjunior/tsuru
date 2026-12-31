// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	check "gopkg.in/check.v1"
)

// The vault flows run only in the shard where scripts/localkube-integration.sh
// installs Vault and sets TSURU_INTEGRATION_vaultnamespace. They run in order
// and share one app and one job: the app gets a private variable in dual
// write, the storage then prunes MongoDB, the app gets a bind and a job gets
// a private variable in prune mode, Vault takes the access of tsurud away for
// a fallback, and the removal of both workloads deletes their paths.

const (
	vaultAppName      = "vault-iapp"
	vaultJobName      = "vault-ijob"
	vaultInstanceName = "vault-bind"
	tsuruNamespace    = "tsuru-system"
)

// vaultCmd runs the vault CLI in the Vault dev server with its root token.
func vaultCmd(args ...string) *Command {
	return K("exec", "-i", "-n", "{{.vaultnamespace}}", "vault-0", "--", "env", "VAULT_TOKEN=root", "vault").WithArgs(args...)
}

// vaultGet returns the values of a path of tsuru in Vault, or nil when the
// path does not exist.
func vaultGet(c *check.C, env *Environment, secretPath string) map[string]string {
	res := vaultCmd("kv", "get", "-format=json", "secret/tsuru/"+secretPath).Run(env)
	if res.ExitCode != 0 {
		c.Assert(res.Stderr.String(), check.Matches, "(?s).*No value found.*", check.Commentf("%v", res))
		return nil
	}
	var kv struct {
		Data struct {
			Data map[string]string
		}
	}
	c.Assert(json.Unmarshal(res.Stdout.Bytes(), &kv), check.IsNil)
	return kv.Data.Data
}

// assertVaultHas checks only the given keys, because tsuru also keeps its own
// private variables, such as TSURU_APPNAME, at the path of an app.
func assertVaultHas(c *check.C, env *Environment, secretPath string, want map[string]string) {
	values := vaultGet(c, env, secretPath)
	for name, value := range want {
		c.Assert(values[name], check.Equals, value, check.Commentf("%s in vault at %s: %v", name, secretPath, values))
	}
}

type mongoEnvVar struct {
	Name   string
	Value  string
	Public bool
}

// mongoWorkload holds the fields of an app or job document that the vault
// flows check. encoding/json matches the lower case names of the database.
type mongoWorkload struct {
	Env         map[string]mongoEnvVar
	ServiceEnvs []mongoEnvVar
	Spec        struct {
		Envs []mongoEnvVar
	}
	SecretStorage *struct {
		Backend string
		Pruned  bool
	}
}

func (w *mongoWorkload) envValue(name string) string {
	if e, ok := w.Env[name]; ok {
		return e.Value
	}
	for _, e := range w.Spec.Envs {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

// mongoFind reads the document of a workload from the MongoDB of tsuru,
// because the tsuru API hides the values of private variables.
func mongoFind(c *check.C, env *Environment, collection, name string) *mongoWorkload {
	script := fmt.Sprintf("EJSON.stringify(db.%s.findOne({name: %q}))", collection, name)
	res := K("exec", "-n", tsuruNamespace, "deploy/tsuru-mongodb", "--",
		"mongosh", "--quiet", "mongodb://tsuru:tsuru@localhost/tsuru", "--eval", script).WithNoExpand().Run(env)
	c.Assert(res, ResultOk)
	var w mongoWorkload
	c.Assert(json.Unmarshal(res.Stdout.Bytes(), &w), check.IsNil, check.Commentf("%v", res))
	return &w
}

// waitUnitsEnv waits until every running unit of the app has the values.
func waitUnitsEnv(c *check.C, env *Environment, appName string, values map[string]string) {
	var last string
	ok := retry(5*time.Minute, func() bool {
		res := K("get", "pods", "-A", "-l", "tsuru.io/app-name="+appName, "--field-selector=status.phase=Running",
			"--no-headers", "-o", "custom-columns=NS:.metadata.namespace,NAME:.metadata.name").Run(env)
		if res.ExitCode != 0 {
			return false
		}
		pods := strings.Fields(res.Stdout.String())
		if len(pods) == 0 {
			return false
		}
		for i := 0; i+1 < len(pods); i += 2 {
			for name, value := range values {
				res = K("exec", "-n", pods[i], pods[i+1], "--", "printenv", name).Run(env)
				last = fmt.Sprintf("%s/%s %s=%q", pods[i], pods[i+1], name, strings.TrimSpace(res.Stdout.String()))
				if strings.TrimSpace(res.Stdout.String()) != value {
					return false
				}
			}
		}
		return true
	})
	c.Assert(ok, check.Equals, true, check.Commentf("units of %s without the values, last: %s", appName, last))
}

// setPruneMongoDB changes secrets:prune-mongodb in the configuration of
// tsurud. tsurud reads it on each write, so a SIGHUP is enough, and a restart
// would break the port-forward of the tests.
func setPruneMongoDB(c *check.C, env *Environment, prune bool) {
	res := K("get", "configmap", "-n", tsuruNamespace, "tsuru-api-config", "-o", `jsonpath={.data.tsuru\.conf}`).WithNoExpand().Run(env)
	c.Assert(res, ResultOk)
	want := "prune-mongodb: " + strconv.FormatBool(prune)
	conf := strings.Replace(res.Stdout.String(), "prune-mongodb: "+strconv.FormatBool(!prune), want, 1)
	c.Assert(conf, check.Matches, "(?s).*"+want+".*")
	patch, err := json.Marshal(map[string]any{"data": map[string]string{"tsuru.conf": conf}})
	c.Assert(err, check.IsNil)
	res = K("patch", "configmap", "-n", tsuruNamespace, "tsuru-api-config", "--type=merge", "-p", string(patch)).WithNoExpand().Run(env)
	c.Assert(res, ResultOk)
	// the kubelet updates the mounted file after about a minute
	ok := retry(3*time.Minute, func() bool {
		return K("exec", "-n", tsuruNamespace, "deploy/tsuru-api", "--", "grep", "-q", want, "/etc/tsuru/tsuru.conf").WithNoExpand().Run(env).ExitCode == 0
	})
	c.Assert(ok, check.Equals, true, check.Commentf("tsuru.conf in the pod without %q", want))
	res = K("exec", "-n", tsuruNamespace, "deploy/tsuru-api", "--", "kill", "-HUP", "1").Run(env)
	c.Assert(res, ResultOk)
}

func deployVaultApp(c *check.C, env *Environment) *Result {
	cwd, err := os.Getwd()
	c.Assert(err, check.IsNil)
	res := T("app", "deploy", "-a", vaultAppName, path.Join(cwd, "fixtures", "versions-app")).Run(env)
	c.Assert(res, ResultOk)
	return res
}

func vaultDualWrite() ExecFlow {
	flow := ExecFlow{
		requires: []string{"vaultnamespace", "team", "poolnames", "installedplatforms"},
		provides: []string{"vaultapp"},
	}
	flow.forward = func(c *check.C, env *Environment) {
		res := T("app", "create", vaultAppName, "python-iplat", "-t", "{{.team}}", "-o", env.Get("poolnames")).Run(env)
		c.Assert(res, ResultOk)
		deployVaultApp(c, env)
		value := fmt.Sprintf("dual-%d", time.Now().UnixNano())
		res = T("env", "set", "-a", vaultAppName, "--private", "VAULT_FIRST="+value).Run(env)
		c.Assert(res, ResultOk)

		assertVaultHas(c, env, "apps/"+vaultAppName, map[string]string{"VAULT_FIRST": value})
		doc := mongoFind(c, env, "apps", vaultAppName)
		c.Assert(doc.envValue("VAULT_FIRST"), check.Equals, value)
		c.Assert(doc.SecretStorage, check.NotNil)
		c.Assert(doc.SecretStorage.Backend, check.Equals, "vault")
		c.Assert(doc.SecretStorage.Pruned, check.Equals, false)
		waitUnitsEnv(c, env, vaultAppName, map[string]string{"VAULT_FIRST": value})

		env.Set("vaultapp", vaultAppName)
		env.Set("vaultfirst", value)
	}
	flow.backward = func(c *check.C, env *Environment) {
		// vaultRemoval removes the app when the flows pass
		T("app", "remove", "-y", "-a", vaultAppName).Run(env)
	}
	return flow
}

func vaultPrune() ExecFlow {
	flow := ExecFlow{
		requires: []string{"vaultnamespace", "vaultapp"},
	}
	flow.forward = func(c *check.C, env *Environment) {
		setPruneMongoDB(c, env, true)
		first := env.Get("vaultfirst")
		second := fmt.Sprintf("pruned-%d", time.Now().UnixNano())
		res := T("env", "set", "-a", vaultAppName, "--private", "VAULT_SECOND="+second).Run(env)
		c.Assert(res, ResultOk)

		assertVaultHas(c, env, "apps/"+vaultAppName, map[string]string{"VAULT_FIRST": first, "VAULT_SECOND": second})
		doc := mongoFind(c, env, "apps", vaultAppName)
		c.Assert(doc.envValue("VAULT_FIRST"), check.Equals, "")
		c.Assert(doc.envValue("VAULT_SECOND"), check.Equals, "")
		c.Assert(doc.SecretStorage, check.NotNil)
		c.Assert(doc.SecretStorage.Pruned, check.Equals, true)

		deployVaultApp(c, env)
		waitUnitsEnv(c, env, vaultAppName, map[string]string{"VAULT_FIRST": first, "VAULT_SECOND": second})
		env.Set("vaultsecond", second)
	}
	return flow
}

// vaultBindPath is the path in Vault of the private variables that the bind
// of vaultBind exports to the app.
func vaultBindPath(env *Environment) string {
	return fmt.Sprintf("apps/%s/services/%s/%s", vaultAppName, env.Get("servicename"), vaultInstanceName)
}

func vaultBind() ExecFlow {
	flow := ExecFlow{
		requires: []string{"vaultnamespace", "vaultapp", "servicename", "team"},
		provides: []string{"vaultbind"},
	}
	flow.forward = func(c *check.C, env *Environment) {
		res := T("service", "instance", "add", "{{.servicename}}", vaultInstanceName, "-t", "{{.team}}").Run(env)
		c.Assert(res, ResultOk)
		res = T("service", "instance", "bind", "{{.servicename}}", vaultInstanceName, "-a", vaultAppName).Run(env)
		c.Assert(res, ResultOk)

		// the envs of a bind are private, see the Public field in service/actions.go
		assertVaultHas(c, env, vaultBindPath(env), map[string]string{"INTEGRATION_ENV": "TRUE"})
		doc := mongoFind(c, env, "apps", vaultAppName)
		var found bool
		for _, e := range doc.ServiceEnvs {
			if e.Name == "INTEGRATION_ENV" {
				found = true
				c.Assert(e.Value, check.Equals, "", check.Commentf("the value of a bind is in MongoDB in prune mode"))
			}
		}
		c.Assert(found, check.Equals, true, check.Commentf("no INTEGRATION_ENV in the service envs of the app: %+v", doc.ServiceEnvs))
		waitUnitsEnv(c, env, vaultAppName, map[string]string{"INTEGRATION_ENV": "TRUE"})

		env.Set("vaultbind", vaultInstanceName)
	}
	flow.backward = func(c *check.C, env *Environment) {
		// serviceCreate cannot destroy the service while the instance exists
		res := T("service", "instance", "remove", "{{.servicename}}", vaultInstanceName, "-f", "-y").Run(env)
		c.Check(res, ResultOk)
	}
	return flow
}

func vaultJob() ExecFlow {
	flow := ExecFlow{
		requires: []string{"vaultnamespace", "team", "poolnames"},
		provides: []string{"vaultjob"},
	}
	flow.forward = func(c *check.C, env *Environment) {
		res := T("job", "create", vaultJobName, "-t", "{{.team}}", "-o", env.Get("poolnames"), "--manual").Run(env)
		c.Assert(res, ResultOk)
		cwd, err := os.Getwd()
		c.Assert(err, check.IsNil)
		res = T("job", "deploy", "-j", vaultJobName, "--dockerfile", path.Join(cwd, "fixtures", "waiting-job")).Run(env)
		c.Assert(res, ResultOk)
		// waiting-job prints a line only for this value
		res = T("env", "set", "-j", vaultJobName, "--private", "TEST_ENV=integration_test").Run(env)
		c.Assert(res, ResultOk)

		assertVaultHas(c, env, "jobs/"+vaultJobName, map[string]string{"TEST_ENV": "integration_test"})
		doc := mongoFind(c, env, "jobs", vaultJobName)
		c.Assert(doc.envValue("TEST_ENV"), check.Equals, "")
		c.Assert(doc.SecretStorage, check.NotNil)
		c.Assert(doc.SecretStorage.Pruned, check.Equals, true)

		res = T("job", "trigger", vaultJobName).Run(env)
		c.Assert(res, ResultOk)
		checkJobCompletedSuccessfully(c, vaultJobName, env)
		res = T("job", "log", vaultJobName).Run(env)
		c.Assert(res, ResultOk)
		c.Assert(res.Stdout.String(), check.Matches, "(?s).*Environment variable TEST_ENV is set to integration_test.*")

		env.Set("vaultjob", vaultJobName)
	}
	flow.backward = func(c *check.C, env *Environment) {
		// vaultRemoval deletes the job when the flows pass
		T("job", "delete", "-y", vaultJobName).Run(env)
	}
	return flow
}

func vaultFallback() ExecFlow {
	flow := ExecFlow{
		requires: []string{"vaultnamespace", "vaultapp", "vaultbind"},
	}
	flow.forward = func(c *check.C, env *Environment) {
		values := map[string]string{"VAULT_FIRST": env.Get("vaultfirst"), "VAULT_SECOND": env.Get("vaultsecond"), "INTEGRATION_ENV": "TRUE"}
		policy, err := os.ReadFile(path.Join("..", "scripts", "vault-tsurud-policy.hcl"))
		c.Assert(err, check.IsNil)
		// Vault reads the policy on each request, so this blocks the token tsurud already has
		res := vaultCmd("policy", "write", "tsurud", "-").WithInput(`path "secret/*" { capabilities = ["deny"] }`).Run(env)
		c.Assert(res, ResultOk)
		restored := false
		restore := func() {
			if restored {
				return
			}
			restored = true
			res := vaultCmd("policy", "write", "tsurud", "-").WithInput(string(policy)).Run(env)
			c.Check(res, ResultOk)
		}
		// a failed assert must not leave tsurud without access for the next flow
		defer restore()

		// a restart updates the Deployment without a build, and only the build
		// reads the storage without the fallback, because it needs the values
		res = T("app", "restart", "-a", vaultAppName).Run(env)
		c.Assert(res, ResultOk)
		c.Assert(res.Stdout.String(), check.Matches, "(?s).*WARNING: the secret storage is unavailable.*")
		waitUnitsEnv(c, env, vaultAppName, values)

		restore()
		res = T("app", "restart", "-a", vaultAppName).Run(env)
		c.Assert(res, ResultOk)
		c.Assert(res.Stdout.String(), check.Not(check.Matches), "(?s).*WARNING: the secret storage is unavailable.*")
		waitUnitsEnv(c, env, vaultAppName, values)
	}
	return flow
}

func vaultRemoval() ExecFlow {
	flow := ExecFlow{
		requires: []string{"vaultnamespace", "vaultapp", "vaultbind", "vaultjob"},
	}
	flow.forward = func(c *check.C, env *Environment) {
		res := T("app", "remove", "-y", "-a", vaultAppName).Run(env)
		c.Assert(res, ResultOk)
		res = T("job", "delete", "-y", vaultJobName).Run(env)
		c.Assert(res, ResultOk)
		// the removal of the app also deletes the path of its bind
		for _, secretPath := range []string{"apps/" + vaultAppName, vaultBindPath(env), "jobs/" + vaultJobName} {
			c.Assert(vaultGet(c, env, secretPath), check.IsNil)
			// Delete removes the metadata, so no version of the path is left
			res = vaultCmd("kv", "metadata", "get", "secret/tsuru/"+secretPath).Run(env)
			c.Assert(res.ExitCode, check.Not(check.Equals), 0)
			c.Assert(res.Stderr.String(), check.Matches, "(?s).*No value found.*", check.Commentf("%v", res))
		}
	}
	return flow
}
