// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	tsuruEnvs "github.com/tsuru/tsuru/envs"
	"github.com/tsuru/tsuru/log"
	appTypes "github.com/tsuru/tsuru/types/app"
	bindTypes "github.com/tsuru/tsuru/types/bind"
	jobTypes "github.com/tsuru/tsuru/types/job"
	"github.com/tsuru/tsuru/types/secret"
)

var secretFallbacks = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: "tsuru",
	Subsystem: "secret_storage",
	Name:      "fallback_total",
	Help:      "The number of operations that used the private values in the cluster because the secret storage failed",
}, []string{"kind"})

// ClusterValues returns the private values that the cluster already has for
// the workload of an owner, by variable name, from its Kubernetes Secret. It
// returns nil when the cluster has no Secret of the owner.
type ClusterValues func(ctx context.Context) (map[string]string, error)

// ResolveAppSecretsWithFallback is ResolveAppSecrets for the operations that
// deliver the values to a workload: deploy, build, restart and rollback.
// When Get on the secret storage fails, it takes the values from the copy in
// the cluster, which can be out of date, and writes a warning to w. MongoDB
// still decides which variables the app has, and a variable that is missing
// in the copy fails the operation.
func ResolveAppSecretsWithFallback(ctx context.Context, app *appTypes.App, w io.Writer, cluster ClusterValues) (*appTypes.App, error) {
	result, err := ResolveAppSecrets(ctx, app)
	if !isStorageGetError(err) {
		return result, err
	}
	owner := secretOwner{kind: "app", name: app.Name}
	src, err := clusterSource(ctx, owner, err, cluster, func(data map[string]string, path string) secret.Values {
		if path == owner.path() {
			return data
		}
		return bindValues(owner, data, path)
	})
	if err != nil {
		return nil, err
	}
	result, err = appWithSecrets(ctx, owner, app, src)
	if err != nil {
		return nil, err
	}
	warnFallback(w, owner)
	return result, nil
}

// ResolveJobSecretsWithFallback does for a job what
// ResolveAppSecretsWithFallback does for an app.
func ResolveJobSecretsWithFallback(ctx context.Context, job *jobTypes.Job, w io.Writer, cluster ClusterValues) (*jobTypes.Job, error) {
	result, err := ResolveJobSecrets(ctx, job)
	if !isStorageGetError(err) {
		return result, err
	}
	owner := secretOwner{kind: "job", name: job.Name}
	// the Secret of a job has the variables of the job and of its binds by name
	src, err := clusterSource(ctx, owner, err, cluster, func(data map[string]string, _ string) secret.Values {
		return data
	})
	if err != nil {
		return nil, err
	}
	result, err = jobWithSecrets(ctx, owner, job, src)
	if err != nil {
		return nil, err
	}
	warnFallback(w, owner)
	return result, nil
}

func isStorageGetError(err error) bool {
	var getErr storageGetError
	return errors.As(err, &getErr)
}

// clusterSource reads the copy in the cluster once. valuesAt returns the
// values of one storage path from the data of the Kubernetes Secret.
func clusterSource(ctx context.Context, owner secretOwner, storageErr error, cluster ClusterValues, valuesAt func(data map[string]string, path string) secret.Values) (secretSource, error) {
	data, err := cluster(ctx)
	if err != nil {
		return secretSource{}, errors.Errorf("%s. Unable to read the copy of the private variables in the cluster: %s", storageErr, err)
	}
	if data == nil {
		return secretSource{}, errors.Errorf("%s. The cluster has no copy of the private variables of %s", storageErr, owner)
	}
	log.Errorf("[secret-storage] %s. Using the copy of the private variables in the cluster", storageErr)
	secretFallbacks.WithLabelValues(owner.kind).Inc()
	return secretSource{
		name: "the copy in the cluster",
		get: func(_ context.Context, path string) (secret.Values, error) {
			return valuesAt(data, path), nil
		},
	}, nil
}

// bindValues returns the values of one bind of an app. The Secret has them in
// TSURU_SERVICES, which keeps the variables of each instance apart.
func bindValues(owner secretOwner, data map[string]string, path string) secret.Values {
	var services map[string][]struct {
		InstanceName string            `json:"instance_name"`
		Envs         map[string]string `json:"envs"`
	}
	// with no valid TSURU_SERVICES, every private variable of a bind is missing
	_ = json.Unmarshal([]byte(data[tsuruEnvs.TsuruServicesEnvVar]), &services)
	for service, instances := range services {
		for _, instance := range instances {
			if owner.servicePath(bindTypes.ServiceEnvVar{ServiceName: service, InstanceName: instance.InstanceName}) == path {
				return instance.Envs
			}
		}
	}
	return nil
}

func warnFallback(w io.Writer, owner secretOwner) {
	if w == nil {
		return
	}
	fmt.Fprintf(w, "\nWARNING: the secret storage is unavailable. This operation uses the private variables of %s that are already in the cluster, and these values can be out of date.\n\n", owner)
}
