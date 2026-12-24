// Copyright 2017 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package provision

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"

	"github.com/pkg/errors"
	"github.com/tsuru/config"
	tsuruEnvs "github.com/tsuru/tsuru/envs"
	"github.com/tsuru/tsuru/servicemanager"
	appTypes "github.com/tsuru/tsuru/types/app"
	bindTypes "github.com/tsuru/tsuru/types/bind"
	jobTypes "github.com/tsuru/tsuru/types/job"
	"github.com/tsuru/tsuru/types/secret"
)

func WebProcessDefaultPort() string {
	port, err := config.Get("docker:run-cmd:port")
	if err != nil {
		return "8888"
	}
	return fmt.Sprint(port)
}

// secretOwner is the app or the job that owns private variables.
type secretOwner struct {
	kind string // "app" or "job"
	name string
}

func (o secretOwner) String() string {
	return fmt.Sprintf("%s %q", o.kind, o.name)
}

func (o secretOwner) path() string {
	return secretPath(o.kind+"s", o.name)
}

func (o secretOwner) servicePath(e bindTypes.ServiceEnvVar) string {
	return secretServicePath(o.kind+"s", o.name, e.ServiceName, e.InstanceName)
}

// ResolveAppSecrets returns the app with the values of its private
// environment variables. Call it before any code that needs the values. When
// the values are in the secret storage, the result is a copy, so the values
// never reach the database through a save of the original app.
func ResolveAppSecrets(ctx context.Context, app *appTypes.App) (*appTypes.App, error) {
	owner := secretOwner{kind: "app", name: app.Name}
	fromStorage, err := privateValuesInStorage(servicemanager.Secret, app.SecretStorage)
	if err != nil {
		return nil, errors.Wrap(err, owner.String())
	}
	if !fromStorage {
		return app, nil
	}
	return appWithSecrets(ctx, owner, app, storageSource(owner))
}

func appWithSecrets(ctx context.Context, owner secretOwner, app *appTypes.App, src secretSource) (*appTypes.App, error) {
	var err error
	result := *app
	result.Env, err = envWithSecrets(ctx, owner, src, app.Env)
	if err != nil {
		return nil, err
	}
	result.ServiceEnvs, err = serviceEnvsWithSecrets(ctx, owner, src, app.ServiceEnvs)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// ResolveJobSecrets does for a job what ResolveAppSecrets does for an app.
func ResolveJobSecrets(ctx context.Context, job *jobTypes.Job) (*jobTypes.Job, error) {
	owner := secretOwner{kind: "job", name: job.Name}
	fromStorage, err := privateValuesInStorage(servicemanager.Secret, job.SecretStorage)
	if err != nil {
		return nil, errors.Wrap(err, owner.String())
	}
	if !fromStorage {
		return job, nil
	}
	return jobWithSecrets(ctx, owner, job, storageSource(owner))
}

func jobWithSecrets(ctx context.Context, owner secretOwner, job *jobTypes.Job, src secretSource) (*jobTypes.Job, error) {
	values, err := src.get(ctx, owner.path())
	if err != nil {
		return nil, err
	}
	result := *job
	result.Spec.Envs = slices.Clone(job.Spec.Envs)
	for i := range result.Spec.Envs {
		e := &result.Spec.Envs[i]
		if e.Public {
			continue
		}
		e.Value, err = secretValue(owner, src, values, e.Name)
		if err != nil {
			return nil, err
		}
	}
	result.Spec.ServiceEnvs, err = serviceEnvsWithSecrets(ctx, owner, src, job.Spec.ServiceEnvs)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// EnvField is a field of an app or a job that holds environment variables.
type EnvField int

const (
	EnvsField EnvField = iota
	ServiceEnvsField
)

// StoreAppSecrets writes the values of the private variables that the write
// changes to the secret storage and sets the marker of the app. The first
// write migrates the app, so it writes every path. A later write of the envs
// writes only the app path, and a later bind writes only the paths of the
// added service envs. The other paths can be out of date in this copy of the
// app, so a later write leaves them. An unbind writes no path, because the
// caller deletes the path of the instance. The app
// must hold the values, so call ResolveAppSecrets first. When
// secrets:prune-mongodb is true, it also removes the private values from the app, so that the caller saves
// none in the database.
//
// Call the returned function after the database write, see putSecrets.
func StoreAppSecrets(ctx context.Context, app *appTypes.App, changed EnvField, added []bindTypes.ServiceEnvVar) (func(context.Context) error, error) {
	owner := secretOwner{kind: "app", name: app.Name}
	marker, removeOld, err := storeSecrets(ctx, owner, app.SecretStorage, changed, added, slices.Collect(maps.Values(app.Env)), app.ServiceEnvs)
	if err != nil {
		return nil, err
	}
	app.SecretStorage = marker
	if marker.Pruned {
		for name, e := range app.Env {
			if !e.Public {
				e.Value = ""
				app.Env[name] = e
			}
		}
		pruneServiceEnvs(app.ServiceEnvs)
	}
	return removeOld, nil
}

// StoreJobSecrets does for a job what StoreAppSecrets does for an app. Call
// ResolveJobSecrets first.
func StoreJobSecrets(ctx context.Context, job *jobTypes.Job, changed EnvField, added []bindTypes.ServiceEnvVar) (func(context.Context) error, error) {
	owner := secretOwner{kind: "job", name: job.Name}
	marker, removeOld, err := storeSecrets(ctx, owner, job.SecretStorage, changed, added, job.Spec.Envs, job.Spec.ServiceEnvs)
	if err != nil {
		return nil, err
	}
	job.SecretStorage = marker
	if marker.Pruned {
		for i := range job.Spec.Envs {
			if !job.Spec.Envs[i].Public {
				job.Spec.Envs[i].Value = ""
			}
		}
		pruneServiceEnvs(job.Spec.ServiceEnvs)
	}
	return removeOld, nil
}

// storeSecrets writes the values of the private variables of the owner to
// the secret storage and returns the marker that the owner must save.
func storeSecrets(ctx context.Context, owner secretOwner, current *secret.Marker, changed EnvField, added []bindTypes.ServiceEnvVar, envs []bindTypes.EnvVar, serviceEnvs []bindTypes.ServiceEnvVar) (*secret.Marker, func(context.Context) error, error) {
	valuesByPath := secretValuesByPath(owner, envs, serviceEnvs)
	if current != nil {
		// a migrated owner gets only the paths that this write changes, see StoreAppSecrets
		keepChangedPaths(valuesByPath, owner, changed, added)
	}
	removeOld, err := putSecrets(ctx, owner, valuesByPath)
	if err != nil {
		return nil, nil, err
	}
	backend, _ := config.GetString("secrets:storage")
	prune, _ := config.GetBool("secrets:prune-mongodb")
	return &secret.Marker{Backend: backend, Pruned: prune}, removeOld, nil
}

// keepChangedPaths removes from valuesByPath every path that the write does
// not change: the owner path when changed is the envs, and the paths of the
// added service envs.
func keepChangedPaths(valuesByPath map[string]secret.Values, owner secretOwner, changed EnvField, added []bindTypes.ServiceEnvVar) {
	changedPaths := map[string]bool{}
	if changed == EnvsField {
		changedPaths[owner.path()] = true
	}
	for _, e := range added {
		changedPaths[owner.servicePath(e)] = true
	}
	maps.DeleteFunc(valuesByPath, func(path string, _ secret.Values) bool {
		return !changedPaths[path]
	})
}

// secretValuesByPath groups the private values of the owner by storage path.
func secretValuesByPath(owner secretOwner, envs []bindTypes.EnvVar, serviceEnvs []bindTypes.ServiceEnvVar) map[string]secret.Values {
	// always write the owner path, so that an unset of the last private variable empties it
	valuesByPath := map[string]secret.Values{owner.path(): {}}
	for _, e := range envs {
		if !e.Public {
			valuesByPath[owner.path()][e.Name] = e.Value
		}
	}
	for _, e := range serviceEnvs {
		if e.Public {
			continue
		}
		path := owner.servicePath(e)
		if valuesByPath[path] == nil {
			valuesByPath[path] = secret.Values{}
		}
		valuesByPath[path][e.Name] = e.Value
	}
	return valuesByPath
}

// putSecrets writes the new values of each path, but keeps the variables that
// the owner removed. If the database write fails after it, the database still
// names those variables, and the storage still has them.
//
// The returned function removes the old variables. Call it after the database
// write succeeds.
func putSecrets(ctx context.Context, owner secretOwner, valuesByPath map[string]secret.Values) (func(context.Context) error, error) {
	pathsWithOld := map[string]secret.Values{}
	for path, values := range valuesByPath {
		current, err := secretGet(ctx, owner, path)
		if err != nil {
			return nil, err
		}
		merged := secret.Values{}
		maps.Copy(merged, current)
		maps.Copy(merged, values)
		if len(merged) > len(values) {
			pathsWithOld[path] = values
		}
		err = secretPut(ctx, owner, path, merged)
		if err != nil {
			return nil, err
		}
	}
	removeOld := func(ctx context.Context) error {
		for path, values := range pathsWithOld {
			err := secretPut(ctx, owner, path, values)
			if err != nil {
				return err
			}
		}
		return nil
	}
	return removeOld, nil
}

func pruneServiceEnvs(serviceEnvs []bindTypes.ServiceEnvVar) {
	for i := range serviceEnvs {
		if !serviceEnvs[i].Public {
			serviceEnvs[i].Value = ""
		}
	}
}

// DeleteAppBindSecrets removes from the secret storage the private values
// that a service instance bind exports to the app.
func DeleteAppBindSecrets(ctx context.Context, app *appTypes.App, serviceName, instanceName string) error {
	return deleteBindSecrets(ctx, secretOwner{kind: "app", name: app.Name}, serviceName, instanceName)
}

// DeleteJobBindSecrets does for a job what DeleteAppBindSecrets does for an app.
func DeleteJobBindSecrets(ctx context.Context, job *jobTypes.Job, serviceName, instanceName string) error {
	return deleteBindSecrets(ctx, secretOwner{kind: "job", name: job.Name}, serviceName, instanceName)
}

// DeleteAppSecrets removes from the secret storage every path of the app:
// the app path and the path of each bind.
func DeleteAppSecrets(ctx context.Context, app *appTypes.App) error {
	return deleteOwnerSecrets(ctx, secretOwner{kind: "app", name: app.Name}, app.ServiceEnvs)
}

// DeleteJobSecrets does for a job what DeleteAppSecrets does for an app.
func DeleteJobSecrets(ctx context.Context, job *jobTypes.Job) error {
	return deleteOwnerSecrets(ctx, secretOwner{kind: "job", name: job.Name}, job.Spec.ServiceEnvs)
}

func deleteOwnerSecrets(ctx context.Context, owner secretOwner, serviceEnvs []bindTypes.ServiceEnvVar) error {
	if !servicemanager.Secret.Enabled() {
		return nil
	}
	paths := map[string]bool{owner.path(): true}
	for _, e := range serviceEnvs {
		paths[owner.servicePath(e)] = true
	}
	for path := range paths {
		err := servicemanager.Secret.Delete(ctx, path)
		if err != nil {
			return errors.Wrapf(err, "unable to remove the private variables of %s from the secret storage", owner)
		}
	}
	return nil
}

func deleteBindSecrets(ctx context.Context, owner secretOwner, serviceName, instanceName string) error {
	path := owner.servicePath(bindTypes.ServiceEnvVar{ServiceName: serviceName, InstanceName: instanceName})
	err := servicemanager.Secret.Delete(ctx, path)
	return errors.Wrapf(err, "unable to remove the private variables of the instance %q of %s from the secret storage", instanceName, owner)
}

// envWithSecrets returns a copy of the app envs with the values of the
// private variables.
func envWithSecrets(ctx context.Context, owner secretOwner, src secretSource, appEnvs map[string]bindTypes.EnvVar) (map[string]bindTypes.EnvVar, error) {
	values, err := src.get(ctx, owner.path())
	if err != nil {
		return nil, err
	}
	envs := maps.Clone(appEnvs)
	for name, e := range envs {
		if e.Public {
			continue
		}
		e.Value, err = secretValue(owner, src, values, e.Name)
		if err != nil {
			return nil, err
		}
		envs[name] = e
	}
	return envs, nil
}

// serviceEnvsWithSecrets returns a copy of the service envs of the owner with
// the values of the private variables.
func serviceEnvsWithSecrets(ctx context.Context, owner secretOwner, src secretSource, serviceEnvs []bindTypes.ServiceEnvVar) ([]bindTypes.ServiceEnvVar, error) {
	envs := slices.Clone(serviceEnvs)

	// read each service instance that has a private variable, one time
	valuesByPath := map[string]secret.Values{}
	for _, e := range envs {
		path := owner.servicePath(e)
		if _, ok := valuesByPath[path]; ok || e.Public {
			continue
		}
		values, err := src.get(ctx, path)
		if err != nil {
			return nil, err
		}
		valuesByPath[path] = values
	}

	// fill the private variables
	for i := range envs {
		e := &envs[i]
		if e.Public {
			continue
		}
		value, err := secretValue(owner, src, valuesByPath[owner.servicePath(*e)], e.Name)
		if err != nil {
			return nil, err
		}
		e.Value = value
	}
	return envs, nil
}

// storageGetError is an error of Get on the secret storage. It is the only
// error that starts the fallback to the copy in the cluster, see
// ResolveAppSecretsWithFallback.
type storageGetError struct{ error }

func (e storageGetError) Unwrap() error { return e.error }

func secretGet(ctx context.Context, owner secretOwner, path string) (secret.Values, error) {
	values, err := servicemanager.Secret.Get(ctx, path)
	if err != nil {
		return nil, storageGetError{errors.Wrapf(err, "unable to read the private variables of %s from the secret storage", owner)}
	}
	return values, nil
}

func secretPut(ctx context.Context, owner secretOwner, path string, values secret.Values) error {
	err := servicemanager.Secret.Put(ctx, path, values)
	return errors.Wrapf(err, "unable to write the private variables of %s to the secret storage", owner)
}

// secretSource is where a resolve reads the values of private variables: the
// secret storage, or the copy in the cluster.
type secretSource struct {
	name string
	get  func(ctx context.Context, path string) (secret.Values, error)
}

func storageSource(owner secretOwner) secretSource {
	return secretSource{
		name: "the secret storage",
		get: func(ctx context.Context, path string) (secret.Values, error) {
			return secretGet(ctx, owner, path)
		},
	}
}

func secretValue(owner secretOwner, src secretSource, values secret.Values, name string) (string, error) {
	v, ok := values[name]
	if !ok {
		// an empty value here would reach the units as an empty secret
		return "", errors.Errorf("private variable %q of %s is not in %s", name, owner, src.name)
	}
	return v, nil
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
