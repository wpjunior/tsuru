// Copyright 2027 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package integration

import (
	"fmt"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	check "gopkg.in/check.v1"
)

// rolloutVersions runs the multi-version commands on Argo Rollouts. The CI
// cluster has Argo Rollouts and the enable-argo-rollouts key
// (scripts/localkube-integration.sh).
func rolloutVersions() ExecFlow {
	flow := ExecFlow{
		matrix: map[string]string{
			"pool": "poolnames",
		},
		requires: []string{"team", "poolnames", "installedplatforms"},
	}
	flow.forward = func(c *check.C, env *Environment) {
		cwd, err := os.Getwd()
		c.Assert(err, check.IsNil)
		appDir := path.Join(cwd, "fixtures", "multiversion-python-app")
		appName := slugifyName(fmt.Sprintf("rollout-%s-iapp", env.Get("pool")))
		res := T("app", "create", appName, "python-iplat", "-t", "{{.team}}", "-o", "{{.pool}}").Run(env)
		c.Assert(res, ResultOk)
		imageToHash := map[string]string{}
		mustFail := func(res *Result, contains string) {
			output := res.Stdout.String() + res.Stderr.String()
			c.Assert(res.ExitCode != 0 && strings.Contains(output, contains), check.Equals, true, check.Commentf("expected a failure with %q: %v", contains, res))
		}

		deployAndMapHash(c, appDir, appName, nil, imageToHash, env)
		waitServedVersions(c, env, appName, "1")

		// The first --new-version moves the process to a Rollout, and the
		// canary gets no traffic.
		deployAndMapHash(c, appDir, appName, []string{"--new-version"}, imageToHash, env)
		res = K("get", "rollouts", "-A", "-l", "tsuru.io/app-name="+appName, "-o", "name").Run(env)
		c.Assert(res, ResultOk)
		c.Assert(strings.TrimSpace(res.Stdout.String()), check.Matches, `rollout\.argoproj\.io/.*-web`)
		waitServedVersions(c, env, appName, "1")
		mustFail(T("env", "set", "ROLLOUT_TEST=1", "-a", appName).Run(env), "promote or remove")

		res, ok := T("app", "router", "version", "add", "2", "-a", appName).Retry(time.Minute, env, RetryOptions{})
		c.Assert(res, ResultOk)
		c.Assert(ok, check.Equals, true)
		waitServedVersions(c, env, appName, "1", "2")
		res, ok = T("app", "router", "version", "remove", "1", "-a", appName).Retry(time.Minute, env, RetryOptions{})
		c.Assert(res, ResultOk)
		c.Assert(ok, check.Equals, true)
		waitServedVersions(c, env, appName, "2")
		mustFail(T("app", "router", "version", "remove", "2", "-a", appName).Run(env), "last routable version")

		res = T("unit", "add", "1", "--version", "2", "-a", appName).Run(env)
		c.Assert(res, ResultOk)
		ok = retry(5*time.Minute, func() bool {
			_, ok := checkReadyUnits(c, appName, env, 3)
			return ok
		})
		c.Assert(ok, check.Equals, true, check.Commentf("version 2 did not get its second unit"))

		// Without the stable version, the canary becomes the stable version.
		res = T("app", "version", "remove", "-a", appName, "--version", "1").Run(env)
		c.Assert(res, ResultOk)
		waitServedVersions(c, env, appName, "2")

		// Without the canary, the stable version stays.
		deployAndMapHash(c, appDir, appName, []string{"--new-version"}, imageToHash, env)
		waitServedVersions(c, env, appName, "2")
		res = T("app", "version", "remove", "-a", appName, "--version", "3").Run(env)
		c.Assert(res, ResultOk)
		waitServedVersions(c, env, appName, "2")

		res = T("app", "stop", "-a", appName).Run(env)
		c.Assert(res, ResultOk)
		ok = retry(3*time.Minute, func() bool {
			_, stopped := checkAppStopped(c, appName, env)
			return stopped
		})
		c.Assert(ok, check.Equals, true)
		res = T("app", "start", "-a", appName).Run(env)
		c.Assert(res, ResultOk)
		waitServedVersions(c, env, appName, "2")

		// A deploy without --new-version rolls out at once on the Rollout.
		deployAndMapHash(c, appDir, appName, nil, imageToHash, env)
		waitServedVersions(c, env, appName, "4")
	}
	flow.backward = func(c *check.C, env *Environment) {
		appName := slugifyName(fmt.Sprintf("rollout-%s-iapp", env.Get("pool")))
		res := T("app", "remove", "-y", "-a", appName).Run(env)
		c.Check(res, ResultOk)
	}
	return flow
}

// waitServedVersions waits until the requests to the app reach exactly the
// given versions, in ascending order.
func waitServedVersions(c *check.C, env *Environment, appName string, expected ...string) {
	var address string
	ok := retry(5*time.Minute, func() bool {
		appInfo, ready := checkAppExternallyAddressable(c, appName, env)
		if ready {
			address = appInfo.Routers[0].Addresses[0]
		}
		return ready
	})
	c.Assert(ok, check.Equals, true, check.Commentf("app %s is not addressable", appName))
	cmd := NewCommand("curl", "-m5", "-sSf", "http://"+address)
	versionRE := regexp.MustCompile(`version: (\d+)`)
	var served []string
	ok = retryWait(5*time.Minute, 2*time.Second, func() bool {
		seen := map[string]bool{}
		for range 20 {
			res := cmd.Run(env)
			parts := versionRE.FindStringSubmatch(res.Stdout.String())
			if res.ExitCode != 0 || parts == nil {
				return false
			}
			seen[parts[1]] = true
		}
		served = slices.Sorted(maps.Keys(seen))
		return slices.Equal(served, expected)
	})
	c.Assert(ok, check.Equals, true, check.Commentf("app %s served versions %v, expected %v", appName, served, expected))
}
