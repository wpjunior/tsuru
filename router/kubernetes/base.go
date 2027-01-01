// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package kubernetes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tsuru/tsuru/router"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// Ported from github.com/tsuru/kubernetes-router (kubernetes/service.go).

const (
	appBaseServiceNamespaceLabel = "router.tsuru.io/base-service-namespace"
	appBaseServiceNameLabel      = "router.tsuru.io/base-service-name"

	// managedServiceLabel is added to every service created by the router
	managedServiceLabel = "tsuru.io/router-lb"
	// externalServiceLabel should be added to every service with tsuru app
	// labels that are NOT created or managed by tsuru itself.
	externalServiceLabel = "tsuru.io/external-controller"
	routerFreezeLabel    = "router.tsuru.io/freeze"

	externalDNSHostnameLabel = "external-dns.alpha.kubernetes.io/hostname"

	defaultServicePort = 8888
	appLabel           = "tsuru.io/app-name"
	teamLabel          = "tsuru.io/app-team"
	domainLabel        = "tsuru.io/domain-name"
	processLabel       = "tsuru.io/app-process"
	appPoolLabel       = "tsuru.io/app-pool"

	customTagPrefixLabel = "tsuru.io/custom-tag-"
)

var ErrNoBackendTarget = errors.New("No default backend target found")

// ErrNoService indicates that the app has no service running
type ErrNoService struct {
	App     string
	Service string
}

func (e ErrNoService) Error() string {
	return fmt.Sprintf("service %q is not found for app %q", e.Service, e.App)
}

// clusterClients holds the clients of one cluster. kubernetes-router used the
// cert-manager clientset and a controller-runtime client. This port uses the
// dynamic client and a REST mapper instead, so tsuru gets no new dependency.
type clusterClients struct {
	Client        kubernetes.Interface
	DynamicClient dynamic.Interface
	RESTMapper    meta.RESTMapper
}

func (k *clusterClients) getWebService(ctx context.Context, appName string, target map[string]string) (*corev1.Service, error) {
	svc, err := k.Client.CoreV1().Services(target["namespace"]).Get(ctx, target["service"], metav1.GetOptions{})
	if err != nil {
		if k8sErrors.IsNotFound(err) {
			return nil, ErrNoService{App: appName, Service: target["service"]}
		}
		return nil, err
	}
	return svc, nil
}

func getDefaultBackendTarget(prefixes []router.BackendPrefix) (map[string]string, error) {
	for _, prefix := range prefixes {
		if prefix.Prefix == "" {
			return prefix.Target, nil
		}
	}

	return nil, ErrNoBackendTarget
}

func addAllBackends(prefixes []router.BackendPrefix) map[string]map[string]string {
	allTargets := map[string]map[string]string{}
	for _, prefix := range prefixes {
		if prefix.Prefix == "" {
			allTargets["default"] = prefix.Target
			continue
		}
		prefixSanitized := strings.ReplaceAll(prefix.Prefix, "_", "-")
		allTargets[prefixSanitized] = prefix.Target
	}
	return allTargets
}

// getBackendTargets returns all targets pointed by the app services or only the base target according to the allBackends flag
func getBackendTargets(prefixes []router.BackendPrefix, allBackends bool) (map[string]map[string]string, error) {
	allTargets := map[string]map[string]string{}
	if allBackends {
		allTargets = addAllBackends(prefixes)
	} else {
		baseTarget, err := getDefaultBackendTarget(prefixes)
		if err != nil {
			return nil, err
		}
		if baseTarget != nil {
			allTargets["default"] = baseTarget
		}
	}
	if allTargets["default"] == nil {
		return nil, ErrNoBackendTarget
	}

	return allTargets, nil
}

func (s *ingressRouter) hashedResourceName(name string) string {
	return hashedResourceName(s.instance, name, 253)
}

func hashedResourceName(instance, name string, limit int) string {
	if instance != "" {
		name += "-" + instance
	}
	if len(name) <= limit {
		return name
	}

	h := sha256.New()
	h.Write([]byte(name))
	hash := fmt.Sprintf("%x", h.Sum(nil))
	return fmt.Sprintf("%s-%s", name[:limit-17], hash[:16])
}

func (s *clusterClients) getStatusForRuntimeObject(ctx context.Context, ns string, kind string, uid types.UID) (string, error) {
	selector := map[string]string{
		"involvedObject.kind": kind,
		"involvedObject.uid":  string(uid),
	}

	eventList, err := s.Client.CoreV1().Events(ns).List(ctx, metav1.ListOptions{
		FieldSelector: labels.SelectorFromSet(labels.Set(selector)).String(),
	})
	if err != nil {
		return "", err
	}

	var buf bytes.Buffer
	reasonMap := map[string]bool{}
	sort.Slice(eventList.Items, func(i, j int) bool {
		return eventList.Items[i].CreationTimestamp.After(eventList.Items[j].CreationTimestamp.Time)
	})

	for _, event := range eventList.Items {
		if reasonMap[event.Reason] {
			continue
		}
		reasonMap[event.Reason] = true

		fmt.Fprintf(&buf, "%s - %s - %s\n", event.CreationTimestamp.Format(time.RFC3339), event.Type, event.Message)
	}

	return buf.String(), nil
}

func mergeMaps(entries ...map[string]string) map[string]string {
	result := make(map[string]string)
	for _, entry := range entries {
		maps.Copy(result, entry)
	}
	return result
}

// diffCNames returns the existing cnames that are not expected anymore.
func diffCNames(existing []string, expected []string) []string {
	var toRemove []string
	for _, e := range existing {
		if !slices.Contains(expected, e) {
			toRemove = append(toRemove, e)
		}
	}
	return toRemove
}
