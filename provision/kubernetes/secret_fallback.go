// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package kubernetes

import (
	"context"
	"io"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/tsuru/tsuru/provision"
	appTypes "github.com/tsuru/tsuru/types/app"
	jobTypes "github.com/tsuru/tsuru/types/job"
	apiv1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// ResolveAppSecretsWithFallback resolves the private values of an app for an
// operation that delivers them to its pods. When the secret storage fails, it
// uses the values in the Kubernetes Secret of the app, see
// provision.ResolveAppSecretsWithFallback.
func ResolveAppSecretsWithFallback(ctx context.Context, client *ClusterClient, a *appTypes.App, w io.Writer) (*appTypes.App, error) {
	return provision.ResolveAppSecretsWithFallback(ctx, a, w, func(ctx context.Context) (map[string]string, error) {
		return appSecretValues(ctx, client, a)
	})
}

// ResolveJobSecretsWithFallback does for a job what
// ResolveAppSecretsWithFallback does for an app.
func ResolveJobSecretsWithFallback(ctx context.Context, client *ClusterClient, job *jobTypes.Job, w io.Writer) (*jobTypes.Job, error) {
	return provision.ResolveJobSecretsWithFallback(ctx, job, w, func(ctx context.Context) (map[string]string, error) {
		s, err := client.CoreV1().Secrets(client.PoolNamespace(job.Pool)).Get(ctx, jobSecretPrefix+job.Name, metav1.GetOptions{})
		if k8sErrors.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, errors.WithStack(err)
		}
		return secretData(s), nil
	})
}

// appSecretValues returns the data of the newest Secret of the deployments of
// the app. Each deployment has its own Secret, and the newest one has the most
// recent values: a restart of one process updates only the Secret of that
// process.
func appSecretValues(ctx context.Context, client *ClusterClient, a *appTypes.App) (map[string]string, error) {
	ns, err := client.AppNamespace(ctx, a)
	if err != nil {
		return nil, err
	}
	selector := labels.SelectorFromSet(provision.SecretLabels(provision.SecretLabelsOpts{
		App:    a,
		Prefix: tsuruLabelPrefix,
	}).ToLabels()).String()
	list, err := client.CoreV1().Secrets(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, errors.WithStack(err)
	}
	var newest *apiv1.Secret
	for i := range list.Items {
		s := &list.Items[i]
		if !strings.HasPrefix(s.Name, appSecretPrefix) {
			continue
		}
		if newest == nil || lastWrite(s).After(lastWrite(newest)) {
			newest = s
		}
	}
	if newest == nil {
		return nil, nil
	}
	return secretData(newest), nil
}

// lastWrite returns the time of the last write of the Secret, from its
// managed fields, or its creation time when it has none.
func lastWrite(s *apiv1.Secret) time.Time {
	t := s.CreationTimestamp.Time
	for _, f := range s.ManagedFields {
		if f.Time != nil && f.Time.After(t) {
			t = f.Time.Time
		}
	}
	return t
}

func secretData(s *apiv1.Secret) map[string]string {
	data := make(map[string]string, len(s.Data))
	for name, value := range s.Data {
		data[name] = string(value)
	}
	return data
}
