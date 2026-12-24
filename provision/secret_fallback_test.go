// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package provision_test

import (
	"bytes"
	"context"
	"errors"

	"github.com/tsuru/tsuru/provision"
	appTypes "github.com/tsuru/tsuru/types/app"
	bindTypes "github.com/tsuru/tsuru/types/bind"
	jobTypes "github.com/tsuru/tsuru/types/job"
	"github.com/tsuru/tsuru/types/secret"
	check "gopkg.in/check.v1"
)

const fallbackWarning = "WARNING: the secret storage is unavailable"

func migratedApp() *appTypes.App {
	return &appTypes.App{
		Name: "myapp",
		Env: map[string]bindTypes.EnvVar{
			"PRIV": {Name: "PRIV"},
			"PUB":  {Name: "PUB", Value: "pub", Public: true},
		},
		ServiceEnvs: []bindTypes.ServiceEnvVar{
			{EnvVar: bindTypes.EnvVar{Name: "DB_PASS"}, ServiceName: "mysql", InstanceName: "db1"},
			{EnvVar: bindTypes.EnvVar{Name: "DB_PASS"}, ServiceName: "mysql", InstanceName: "db2"},
		},
		SecretStorage: &secret.Marker{Backend: "vault", Pruned: true},
	}
}

func clusterValues(data map[string]string, err error) provision.ClusterValues {
	return func(context.Context) (map[string]string, error) { return data, err }
}

func (s *S) TestResolveAppSecretsWithFallback(c *check.C) {
	s.mockService.Secret.Disabled = false
	s.mockService.Secret.GetErr = errors.New("vault is down")
	var out bytes.Buffer
	got, err := provision.ResolveAppSecretsWithFallback(context.TODO(), migratedApp(), &out, clusterValues(map[string]string{
		"PRIV":           "old",
		"DB_PASS":        "two",
		"TSURU_SERVICES": `{"mysql":[{"instance_name":"db1","envs":{"DB_PASS":"one"}},{"instance_name":"db2","envs":{"DB_PASS":"two"}}]}`,
	}, nil))
	c.Assert(err, check.IsNil)
	c.Assert(got.Env["PRIV"].Value, check.Equals, "old")
	c.Assert(got.Env["PUB"].Value, check.Equals, "pub")
	// each bind gets its own value, from TSURU_SERVICES
	c.Assert(got.ServiceEnvs[0].Value, check.Equals, "one")
	c.Assert(got.ServiceEnvs[1].Value, check.Equals, "two")
	c.Assert(out.String(), check.Matches, "(?s).*"+fallbackWarning+".*")
}

func (s *S) TestResolveAppSecretsWithFallbackErrors(c *check.C) {
	s.mockService.Secret.Disabled = false
	notCalled := func(context.Context) (map[string]string, error) {
		c.Fatal("the cluster must not be read")
		return nil, nil
	}
	var out bytes.Buffer

	// a variable that the storage lacks is not a failure of Get
	_, err := provision.ResolveAppSecretsWithFallback(context.TODO(), migratedApp(), &out, notCalled)
	c.Assert(err, check.ErrorMatches, `private variable "PRIV" of app "myapp" is not in the secret storage`)

	s.mockService.Secret.GetErr = errors.New("vault is down")
	_, err = provision.ResolveAppSecretsWithFallback(context.TODO(), migratedApp(), &out, clusterValues(nil, nil))
	c.Assert(err, check.ErrorMatches, `.*vault is down\. The cluster has no copy of the private variables of app "myapp"`)

	_, err = provision.ResolveAppSecretsWithFallback(context.TODO(), migratedApp(), &out, clusterValues(nil, errors.New("forbidden")))
	c.Assert(err, check.ErrorMatches, `.*vault is down\. Unable to read the copy of the private variables in the cluster: forbidden`)

	_, err = provision.ResolveAppSecretsWithFallback(context.TODO(), migratedApp(), &out, clusterValues(map[string]string{"PRIV": "old"}, nil))
	c.Assert(err, check.ErrorMatches, `private variable "DB_PASS" of app "myapp" is not in the copy in the cluster`)

	c.Assert(out.String(), check.Equals, "")
}

func (s *S) TestResolveJobSecretsWithFallback(c *check.C) {
	s.mockService.Secret.Disabled = false
	s.mockService.Secret.GetErr = errors.New("vault is down")
	j := &jobTypes.Job{
		Name: "myjob",
		Spec: jobTypes.JobSpec{
			Envs: []bindTypes.EnvVar{{Name: "PRIV"}},
			ServiceEnvs: []bindTypes.ServiceEnvVar{
				{EnvVar: bindTypes.EnvVar{Name: "DB_PASS"}, ServiceName: "mysql", InstanceName: "db1"},
			},
		},
		SecretStorage: &secret.Marker{Backend: "vault", Pruned: true},
	}
	var out bytes.Buffer
	got, err := provision.ResolveJobSecretsWithFallback(context.TODO(), j, &out, clusterValues(map[string]string{"PRIV": "old", "DB_PASS": "one"}, nil))
	c.Assert(err, check.IsNil)
	c.Assert(got.Spec.Envs[0].Value, check.Equals, "old")
	c.Assert(got.Spec.ServiceEnvs[0].Value, check.Equals, "one")
	c.Assert(out.String(), check.Matches, "(?s).*"+fallbackWarning+".*")

	_, err = provision.ResolveJobSecretsWithFallback(context.TODO(), j, &out, clusterValues(map[string]string{"PRIV": "old"}, nil))
	c.Assert(err, check.ErrorMatches, `private variable "DB_PASS" of job "myjob" is not in the copy in the cluster`)
}
