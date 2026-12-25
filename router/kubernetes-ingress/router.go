// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package kubernetesingress is a router that manages Ingress objects in the
// cluster of the app's pool. It replaces kubernetes-router in ingress and
// ingress-nginx mode, and it creates the same objects, so an existing "api"
// router can switch to this type in place.
package kubernetesingress

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"sync"
	"time"

	"github.com/pkg/errors"
	tsuruConfig "github.com/tsuru/config"
	kubeProv "github.com/tsuru/tsuru/provision/kubernetes"
	"github.com/tsuru/tsuru/router"
	"github.com/tsuru/tsuru/servicemanager"
	appTypes "github.com/tsuru/tsuru/types/app"
	provTypes "github.com/tsuru/tsuru/types/provision"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/restmapper"
)

const (
	routerType      = "kubernetes-ingress"
	provisionerName = "kubernetes"

	modeIngress      = "ingress"
	modeIngressNginx = "ingress-nginx"

	defaultTimeout = 10 * time.Second
)

var (
	_ router.Router    = &ingressRouter{}
	_ router.TLSRouter = &ingressRouter{}
)

func init() {
	router.Register(routerType, createRouter)
}

func createRouter(routerName string, config router.ConfigGetter) (router.Router, error) {
	r := &ingressRouter{name: routerName, timeout: defaultTimeout, DomainSuffix: "local"}
	mode := modeIngress
	var timeout string
	stringKeys := map[string]*string{
		"mode":                       &mode,
		"instance":                   &r.instance,
		"ingress-domain":             &r.DomainSuffix,
		"ingress-class":              &r.IngressClass,
		"ingress-annotations-prefix": &r.AnnotationsPrefix,
		"ingress-address-scheme":     &r.AddressScheme,
		"k8s-timeout":                &timeout,
	}
	for key, dst := range stringKeys {
		if err := readKey(config.GetString, key, dst); err != nil {
			return nil, err
		}
	}
	if err := readKey(config.GetBool, "use-ingress-class-name", &r.UseIngressClassName); err != nil {
		return nil, err
	}
	if err := readKey(config.GetInt, "ingress-http-port", &r.HTTPPort); err != nil {
		return nil, err
	}
	if mode == "" {
		mode = modeIngress
	}
	if mode != modeIngress && mode != modeIngressNginx {
		return nil, errors.Errorf("invalid mode %q, use %q or %q", mode, modeIngress, modeIngressNginx)
	}
	if mode == modeIngressNginx {
		r.IngressClass = "nginx"
		r.AnnotationsPrefix = "nginx.ingress.kubernetes.io"
	}
	var err error
	if timeout != "" {
		if r.timeout, err = time.ParseDuration(timeout); err != nil {
			return nil, errors.Wrap(err, "invalid k8s-timeout")
		}
	}
	mapKeys := map[string]*map[string]string{
		"opts-to-ingress-annotations":     &r.OptsAsAnnotations,
		"opts-to-ingress-annotations-doc": &r.OptsAsAnnotationsDocs,
		"k8s-labels":                      &r.Labels,
		"k8s-annotations":                 &r.Annotations,
	}
	for key, dst := range mapKeys {
		if *dst, err = mapFromConfig(config, key); err != nil {
			return nil, err
		}
	}
	defaultOpts, err := mapFromConfig(config, "default-opts")
	if err != nil {
		return nil, err
	}
	for k, v := range defaultOpts {
		r.defaultOpts = append(r.defaultOpts, k+"="+v)
	}
	// kubernetes-router reported no TLS support when the http-only opt came by header.
	if defaultOpts[HTTPOnly] == "true" {
		return &struct{ router.Router }{r}, nil
	}
	return r, nil
}

// readKey sets dst from the configuration key. A missing key keeps dst as it
// is, and a value of the wrong type is an error, so a typo such as a number
// in "instance" does not rename every object.
func readKey[T any](get func(string) (T, error), key string, dst *T) error {
	v, err := get(key)
	if err != nil {
		var notFound tsuruConfig.ErrKeyNotFound
		if errors.As(err, &notFound) {
			return nil
		}
		return errors.Wrapf(err, "invalid %s", key)
	}
	*dst = v
	return nil
}

func mapFromConfig(config router.ConfigGetter, key string) (map[string]string, error) {
	raw, _ := config.Get(key)
	if raw == nil {
		return nil, nil
	}
	result := map[string]string{}
	switch m := raw.(type) {
	case map[any]any:
		for k, v := range m {
			result[fmt.Sprint(k)] = fmt.Sprint(v)
		}
	default:
		return nil, errors.Errorf("invalid %s configuration, expected a map, got %v", key, raw)
	}
	return result, nil
}

func (k *ingressRouter) GetName() string { return k.name }

func (k *ingressRouter) GetType() string { return routerType }

// appCluster holds the clients of the app's cluster and the app namespace.
// forApp builds one at the start of each call.
type appCluster struct {
	*clusterClients
	namespace string
}

func (k *ingressRouter) forApp(ctx context.Context, app *appTypes.App) (*appCluster, error) {
	clients, namespace, err := clientsForApp(ctx, app, k.timeout)
	if err != nil {
		return nil, err
	}
	return &appCluster{clusterClients: clients, namespace: namespace}, nil
}

// addDefaultOpts is a copy of the one in router/api.
func addDefaultOpts(app *appTypes.App, opts map[string]any) map[string]any {
	mergedOpts := make(map[string]any)
	maps.Copy(mergedOpts, opts)
	prefix := "tsuru.io/"
	mergedOpts[prefix+"app-pool"] = app.Pool
	mergedOpts[prefix+"app-teamowner"] = app.TeamOwner
	mergedOpts[prefix+"app-teams"] = app.Teams
	return mergedOpts
}

type cachedClients struct {
	cluster provTypes.Cluster
	timeout time.Duration
	clients *clusterClients
	prov    *kubeProv.ClusterClient
}

var (
	clientsMu    sync.Mutex
	clientsCache = map[string]cachedClients{}
)

// clientsForApp returns the clients of the cluster of the app's pool and the
// app namespace. Tests replace it.
var clientsForApp = func(ctx context.Context, app *appTypes.App, timeout time.Duration) (*clusterClients, string, error) {
	cluster, err := servicemanager.Cluster.FindByPool(ctx, provisionerName, app.Pool)
	if err != nil {
		return nil, "", err
	}
	cached, err := cachedClientsFor(cluster, timeout)
	if err != nil {
		return nil, "", err
	}
	namespace, err := cached.prov.AppNamespace(ctx, app)
	if err != nil {
		return nil, "", err
	}
	return cached.clients, namespace, nil
}

func cachedClientsFor(cluster *provTypes.Cluster, timeout time.Duration) (cachedClients, error) {
	clientsMu.Lock()
	defer clientsMu.Unlock()
	cached, ok := clientsCache[cluster.Name]
	if ok && cached.timeout == timeout && reflect.DeepEqual(cached.cluster, *cluster) {
		return cached, nil
	}
	prov, err := kubeProv.NewClusterClient(cluster)
	if err != nil {
		return cachedClients{}, err
	}
	if err = prov.SetTimeout(timeout); err != nil {
		return cachedClients{}, err
	}
	dynamicClient, err := dynamic.NewForConfig(prov.RestConfig())
	if err != nil {
		return cachedClients{}, err
	}
	cached = cachedClients{
		cluster: *cluster,
		timeout: timeout,
		prov:    prov,
		clients: &clusterClients{
			Client:        prov,
			DynamicClient: dynamicClient,
			RESTMapper:    restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(prov.Discovery())),
		},
	}
	clientsCache[cluster.Name] = cached
	return cached, nil
}
