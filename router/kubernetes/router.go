// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package kubernetes has the routers that write Kubernetes objects in the
// cluster of the app's pool. The kubernetes-ingress type manages Ingress
// objects, and the kubernetes-loadbalancer type manages Services of type
// LoadBalancer. They replace kubernetes-router and create the same objects,
// so an existing "api" router can switch to one of these types in place.
package kubernetes

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/pkg/errors"
	tsuruConfig "github.com/tsuru/config"
	kubeProv "github.com/tsuru/tsuru/provision/kubernetes"
	"github.com/tsuru/tsuru/router"
	"github.com/tsuru/tsuru/servicemanager"
	appTypes "github.com/tsuru/tsuru/types/app"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/restmapper"
)

const (
	ingressRouterType      = "kubernetes-ingress"
	loadBalancerRouterType = "kubernetes-loadbalancer"
	provisionerName        = "kubernetes"

	modeIngress      = "ingress"
	modeIngressNginx = "ingress-nginx"

	defaultTimeout = 10 * time.Second
)

var (
	_ router.Router    = &ingressRouter{}
	_ router.TLSRouter = &ingressRouter{}
)

func init() {
	router.Register(ingressRouterType, createIngressRouter)
	router.Register(loadBalancerRouterType, createLBRouter)
}

// baseRouter holds what the router types of this package share.
type baseRouter struct {
	name    string
	timeout time.Duration
	// instance is part of every object name, as the X-Router-Instance header
	// was in kubernetes-router.
	instance string
	// defaultOpts are "key=value" opts, as the X-Router-Opt headers were in
	// kubernetes-router.
	defaultOpts []string
	Labels      map[string]string
	Annotations map[string]string
}

// newBaseRouter reads the configuration keys that all the router types have.
func newBaseRouter(routerName string, config router.ConfigGetter) (baseRouter, error) {
	b := baseRouter{name: routerName, timeout: defaultTimeout}
	var timeout string
	if err := readKey(config.GetString, "instance", &b.instance); err != nil {
		return b, err
	}
	if err := readKey(config.GetString, "k8s-timeout", &timeout); err != nil {
		return b, err
	}
	var err error
	if timeout != "" {
		if b.timeout, err = time.ParseDuration(timeout); err != nil {
			return b, errors.Wrap(err, "invalid k8s-timeout")
		}
	}
	if b.Labels, err = mapFromConfig(config, "k8s-labels"); err != nil {
		return b, err
	}
	if b.Annotations, err = mapFromConfig(config, "k8s-annotations"); err != nil {
		return b, err
	}
	defaultOpts, err := mapFromConfig(config, "default-opts")
	if err != nil {
		return b, err
	}
	for k, v := range defaultOpts {
		b.defaultOpts = append(b.defaultOpts, k+"="+v)
	}
	// The load balancer stores these opts in an annotation, so the order must not change between calls.
	sort.Strings(b.defaultOpts)
	return b, nil
}

func createIngressRouter(routerName string, config router.ConfigGetter) (router.Router, error) {
	base, err := newBaseRouter(routerName, config)
	if err != nil {
		return nil, err
	}
	r := &ingressRouter{baseRouter: base, DomainSuffix: "local"}
	mode := modeIngress
	stringKeys := map[string]*string{
		"mode":                       &mode,
		"ingress-domain":             &r.DomainSuffix,
		"ingress-class":              &r.IngressClass,
		"ingress-annotations-prefix": &r.AnnotationsPrefix,
		"ingress-address-scheme":     &r.AddressScheme,
	}
	for key, dst := range stringKeys {
		if err = readKey(config.GetString, key, dst); err != nil {
			return nil, err
		}
	}
	if err = readKey(config.GetBool, "use-ingress-class-name", &r.UseIngressClassName); err != nil {
		return nil, err
	}
	if err = readKey(config.GetInt, "ingress-http-port", &r.HTTPPort); err != nil {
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
	if r.OptsAsAnnotations, err = mapFromConfig(config, "opts-to-ingress-annotations"); err != nil {
		return nil, err
	}
	if r.OptsAsAnnotationsDocs, err = mapFromConfig(config, "opts-to-ingress-annotations-doc"); err != nil {
		return nil, err
	}
	// kubernetes-router reported no TLS support when the http-only opt came by header.
	if slices.Contains(r.defaultOpts, HTTPOnly+"=true") {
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
	return stringMap(key, raw)
}

func stringMap(key string, raw any) (map[string]string, error) {
	if raw == nil {
		return nil, nil
	}
	m, ok := raw.(map[any]any)
	if !ok {
		return nil, errors.Errorf("invalid %s configuration, expected a map, got %v", key, raw)
	}
	result := map[string]string{}
	for k, v := range m {
		result[fmt.Sprint(k)] = fmt.Sprint(v)
	}
	return result, nil
}

func createLBRouter(routerName string, config router.ConfigGetter) (router.Router, error) {
	base, err := newBaseRouter(routerName, config)
	if err != nil {
		return nil, err
	}
	r := &lbRouter{baseRouter: base}
	if r.OptsAsLabels, err = mapFromConfig(config, "opts-to-label"); err != nil {
		return nil, err
	}
	if r.OptsAsLabelsDocs, err = mapFromConfig(config, "opts-to-label-doc"); err != nil {
		return nil, err
	}
	if raw, _ := config.Get("pool-labels"); raw != nil {
		pools, ok := raw.(map[any]any)
		if !ok {
			return nil, errors.Errorf("invalid pool-labels configuration, expected a map, got %v", raw)
		}
		r.PoolLabels = map[string]map[string]string{}
		for pool, labels := range pools {
			key := fmt.Sprint(pool)
			if r.PoolLabels[key], err = stringMap("pool-labels:"+key, labels); err != nil {
				return nil, err
			}
		}
	}
	return r, nil
}

func (k *baseRouter) GetName() string { return k.name }

func (k *ingressRouter) GetType() string { return ingressRouterType }

// appCluster holds the clients of the app's cluster and the app namespace.
// forApp builds one at the start of each call.
type appCluster struct {
	*clusterClients
	namespace string
}

func (k *baseRouter) forApp(ctx context.Context, app *appTypes.App) (*appCluster, error) {
	clients, namespace, err := clientsForApp(ctx, app, k.timeout)
	if err != nil {
		return nil, err
	}
	return &appCluster{clusterClients: clients, namespace: namespace}, nil
}

// addDefaultOpts adds the tsuru.io/app-pool and tsuru.io/app-teamowner opts,
// as router/api did. The app-teams opt that router/api also added was not a
// string, so kubernetes-router ignored it, and it is not added here.
func addDefaultOpts(app *appTypes.App, opts map[string]any) map[string]any {
	mergedOpts := maps.Clone(opts)
	if mergedOpts == nil {
		mergedOpts = map[string]any{}
	}
	mergedOpts["tsuru.io/app-pool"] = app.Pool
	mergedOpts["tsuru.io/app-teamowner"] = app.TeamOwner
	return mergedOpts
}

// instrument records a call in the router metrics, as router/api did for
// each request to kubernetes-router. Use it as defer k.instrument(&err)().
func (k *baseRouter) instrument(err *error) func() {
	done := router.InstrumentRequest(k.name)
	return func() { done(*err) }
}

// clientsForApp returns the clients of the cluster of the app's pool and the
// app namespace. It builds new clients on each call, as the provisioner does,
// so a new address of the cluster and a new issuer CRD are found. Tests
// replace it.
var clientsForApp = func(ctx context.Context, app *appTypes.App, timeout time.Duration) (*clusterClients, string, error) {
	cluster, err := servicemanager.Cluster.FindByPool(ctx, provisionerName, app.Pool)
	if err != nil {
		return nil, "", err
	}
	prov, err := kubeProv.NewClusterClient(cluster)
	if err != nil {
		return nil, "", err
	}
	if err = prov.SetTimeout(timeout); err != nil {
		return nil, "", err
	}
	dynamicClient, err := dynamic.NewForConfig(prov.RestConfig())
	if err != nil {
		return nil, "", err
	}
	namespace, err := prov.AppNamespace(ctx, app)
	if err != nil {
		return nil, "", err
	}
	return &clusterClients{
		Client:        prov,
		DynamicClient: dynamicClient,
		RESTMapper:    restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(prov.Discovery())),
	}, namespace, nil
}
