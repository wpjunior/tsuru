// Copyright 2017 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package provision

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"

	"github.com/pkg/errors"
	"github.com/tsuru/config"
	tsuruEnvs "github.com/tsuru/tsuru/envs"
	"github.com/tsuru/tsuru/servicemanager"
	appTypes "github.com/tsuru/tsuru/types/app"
	bindTypes "github.com/tsuru/tsuru/types/bind"
	"github.com/tsuru/tsuru/types/secret"
)

func WebProcessDefaultPort() string {
	port, err := config.Get("docker:run-cmd:port")
	if err != nil {
		return "8888"
	}
	return fmt.Sprint(port)
}

// ResolveAppSecrets returns the app with the values of its private
// environment variables. Call it before any code that needs the values. When
// the values are in the secret storage, the result is a copy, so the values
// never reach the database through a save of the original app.
func ResolveAppSecrets(ctx context.Context, app *appTypes.App) (*appTypes.App, error) {
	fromStorage, err := secret.FromStorage(servicemanager.Secret, app.SecretStorage)
	if err != nil {
		return nil, errors.Wrapf(err, "app %q", app.Name)
	}
	if !fromStorage {
		return app, nil
	}
	paths := map[string]secret.Values{}
	value := func(path, name string) (string, error) {
		values, ok := paths[path]
		if !ok {
			values, err = servicemanager.Secret.Get(ctx, path)
			if err != nil {
				return "", errors.Wrapf(err, "unable to read the private variables of app %q from the secret storage", app.Name)
			}
			paths[path] = values
		}
		v, ok := values[name]
		if !ok {
			// an empty value here would reach the units as an empty secret
			return "", errors.Errorf("private variable %q of app %q is not in the secret storage", name, app.Name)
		}
		return v, nil
	}
	resolved := *app
	resolved.Env = make(map[string]bindTypes.EnvVar, len(app.Env))
	for name, e := range app.Env {
		if !e.Public {
			e.Value, err = value(secret.Path("apps", app.Name), e.Name)
			if err != nil {
				return nil, err
			}
		}
		resolved.Env[name] = e
	}
	resolved.ServiceEnvs = slices.Clone(app.ServiceEnvs)
	for i := range resolved.ServiceEnvs {
		e := &resolved.ServiceEnvs[i]
		if e.Public {
			continue
		}
		e.Value, err = value(secret.ServicePath("apps", app.Name, e.ServiceName, e.InstanceName), e.Name)
		if err != nil {
			return nil, err
		}
	}
	return &resolved, nil
}

// Envs returns a map representing the apps environment variables.
func EnvsForApp(app *appTypes.App) map[string]bindTypes.EnvVar {
	mergedEnvs := make(map[string]bindTypes.EnvVar, len(app.Env)+len(app.ServiceEnvs)+1)
	toInterpolate := make(map[string]string)
	var toInterpolateKeys []string
	for _, e := range app.Env {
		mergedEnvs[e.Name] = e
		if e.Alias != "" {
			toInterpolate[e.Name] = e.Alias
			toInterpolateKeys = append(toInterpolateKeys, e.Name)
		}
	}
	for _, e := range app.ServiceEnvs {
		envVar := e.EnvVar
		envVar.ManagedBy = fmt.Sprintf("%s/%s", e.ServiceName, e.InstanceName)
		mergedEnvs[e.Name] = envVar
	}
	sort.Strings(toInterpolateKeys)
	for _, envName := range toInterpolateKeys {
		tsuruEnvs.Interpolate(mergedEnvs, toInterpolate, envName, toInterpolate[envName])
	}
	mergedEnvs[tsuruEnvs.TsuruServicesEnvVar] = tsuruEnvs.ServiceEnvsFromEnvVars(app.ServiceEnvs)

	mergedEnvs["TSURU_APPNAME"] = bindTypes.EnvVar{
		Name:      "TSURU_APPNAME",
		Value:     app.Name,
		ManagedBy: "tsuru",
		Public:    true,
	}

	mergedEnvs["TSURU_APPDIR"] = bindTypes.EnvVar{
		Name:      "TSURU_APPDIR",
		Value:     appTypes.DefaultAppDir,
		ManagedBy: "tsuru",
		Public:    true,
	}

	return mergedEnvs
}

func EnvsForAppAndVersion(a *appTypes.App, process string, version appTypes.AppVersion) []bindTypes.EnvVar {
	var envs []bindTypes.EnvVar

	for _, envData := range EnvsForApp(a) {
		envs = append(envs, envData)
	}
	sort.Slice(envs, func(i int, j int) bool {
		return envs[i].Name < envs[j].Name
	})
	envs = append(envs, bindTypes.EnvVar{Name: "TSURU_PROCESSNAME", Value: process, Public: true})
	if version != nil {
		envs = append(envs, bindTypes.EnvVar{Name: "TSURU_APPVERSION", Value: strconv.Itoa(version.Version()), Public: true})
	}

	host, _ := config.GetString("host")
	envs = append(envs, bindTypes.EnvVar{Name: "TSURU_HOST", Value: host, Public: true})

	envs = append(envs, DefaultWebPortEnvs()...)

	return envs
}

func DefaultWebPortEnvs() []bindTypes.EnvVar {
	port := WebProcessDefaultPort()
	return []bindTypes.EnvVar{
		{Name: "port", Value: port, Public: true},
		{Name: "PORT", Value: port, Public: true},
	}
}
