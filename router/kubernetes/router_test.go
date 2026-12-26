// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package kubernetes

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kubeProv "github.com/tsuru/tsuru/provision/kubernetes"
	tsuruv1 "github.com/tsuru/tsuru/provision/kubernetes/pkg/apis/tsuru/v1"
	tsuruv1clientset "github.com/tsuru/tsuru/provision/kubernetes/pkg/client/clientset/versioned"
	tsurufake "github.com/tsuru/tsuru/provision/kubernetes/pkg/client/clientset/versioned/fake"
	"github.com/tsuru/tsuru/router"
	"github.com/tsuru/tsuru/servicemanager"
	appTypes "github.com/tsuru/tsuru/types/app"
	provTypes "github.com/tsuru/tsuru/types/provision"
	v1 "k8s.io/api/core/v1"
	networkingV1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
)

// realClientsForApp keeps the production clientsForApp, because withClients replaces it.
var realClientsForApp = clientsForApp

func TestCreateRouterConfig(t *testing.T) {
	r, err := createIngressRouter("r1", router.ConfigGetterFromData(map[string]any{
		"instance":                    "inst",
		"ingress-domain":              "apps.example.com",
		"ingress-class":               "custom",
		"use-ingress-class-name":      true,
		"ingress-annotations-prefix":  "prefix.io",
		"ingress-http-port":           8080,
		"ingress-address-scheme":      "https",
		"k8s-timeout":                 "3s",
		"opts-to-ingress-annotations": map[string]any{"my-opt": "example.com/my-opt"},
		"k8s-labels":                  map[string]any{"l1": "v1"},
		"default-opts":                map[string]any{"route": "/api"},
	}))
	require.NoError(t, err)
	ir := r.(*ingressRouter)
	assert.Equal(t, "r1", ir.GetName())
	assert.Equal(t, "kubernetes-ingress", ir.GetType())
	assert.Equal(t, "inst", ir.instance)
	assert.Equal(t, 3*time.Second, ir.timeout)
	assert.Equal(t, []string{"route=/api"}, ir.defaultOpts)
	assert.Equal(t, map[string]string{"l1": "v1"}, ir.Labels)
	assert.Equal(t, "apps.example.com", ir.DomainSuffix)
	assert.Equal(t, "custom", ir.IngressClass)
	assert.True(t, ir.UseIngressClassName)
	assert.Equal(t, "prefix.io", ir.AnnotationsPrefix)
	assert.Equal(t, 8080, ir.HTTPPort)
	assert.Equal(t, "https", ir.AddressScheme)
	assert.Equal(t, map[string]string{"my-opt": "example.com/my-opt"}, ir.OptsAsAnnotations)
}

func TestCreateRouterDefaults(t *testing.T) {
	r, err := createIngressRouter("r1", router.ConfigGetterFromData(map[string]any{}))
	require.NoError(t, err)
	ir := r.(*ingressRouter)
	assert.Equal(t, "local", ir.DomainSuffix)
	assert.Equal(t, 10*time.Second, ir.timeout)
	assert.Equal(t, "", ir.instance)
}

func TestCreateRouterIngressNginxPreset(t *testing.T) {
	r, err := createIngressRouter("r1", router.ConfigGetterFromData(map[string]any{
		"mode":          "ingress-nginx",
		"ingress-class": "ignored",
	}))
	require.NoError(t, err)
	ir := r.(*ingressRouter)
	assert.Equal(t, "nginx", ir.IngressClass)
	assert.Equal(t, "nginx.ingress.kubernetes.io", ir.AnnotationsPrefix)
}

func TestCreateRouterInvalidConfig(t *testing.T) {
	_, err := createIngressRouter("r1", router.ConfigGetterFromData(map[string]any{"mode": "service"}))
	assert.ErrorContains(t, err, `invalid mode "service"`)
	_, err = createIngressRouter("r1", router.ConfigGetterFromData(map[string]any{"k8s-labels": "a=b"}))
	assert.ErrorContains(t, err, "invalid k8s-labels configuration")
	_, err = createIngressRouter("r1", router.ConfigGetterFromData(map[string]any{"k8s-timeout": "ten"}))
	assert.ErrorContains(t, err, "invalid k8s-timeout")
}

func TestCreateRouterHTTPOnlyHasNoTLS(t *testing.T) {
	r, err := createIngressRouter("r1", router.ConfigGetterFromData(map[string]any{}))
	require.NoError(t, err)
	_, ok := r.(router.TLSRouter)
	assert.True(t, ok)

	r, err = createIngressRouter("r1", router.ConfigGetterFromData(map[string]any{
		"default-opts": map[string]any{"http-only": "true"},
	}))
	require.NoError(t, err)
	_, ok = r.(router.TLSRouter)
	assert.False(t, ok)
}

func TestRouterEnsureBackendWithInstanceAndDefaultOpts(t *testing.T) {
	client := fake.NewSimpleClientset()
	require.NoError(t, createAppWebService(client, "default", "test"))
	withClients(&clusterClients{
		Client:        client,
		DynamicClient: newFakeDynamicClient(),
	})

	r, err := createIngressRouter("r1", router.ConfigGetterFromData(map[string]any{
		"instance":       "inst",
		"ingress-domain": "mycloud.com",
		"k8s-labels":     map[string]any{"controller": "c"},
		"default-opts":   map[string]any{"my-opt": "default", "route": "/api"},
	}))
	require.NoError(t, err)
	app := &appTypes.App{Name: "test", Pool: "pool1", TeamOwner: "team1", Teams: []string{"team1"}}
	err = r.EnsureBackend(ctx, app, router.EnsureBackendOpts{
		Team:     "team1",
		Opts:     map[string]any{"my-opt": "v"},
		Prefixes: []router.BackendPrefix{{Target: map[string]string{"service": "test-web", "namespace": "default"}}},
	})
	require.NoError(t, err)

	ing, err := client.NetworkingV1().Ingresses("default").Get(ctx, "kubernetes-router-test-ingress-inst", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "test.mycloud.com", ing.Spec.Rules[0].Host)
	assert.Equal(t, "/api", ing.Spec.Rules[0].HTTP.Paths[0].Path)
	assert.Equal(t, "c", ing.Labels["controller"])
	// router/api sent these opts, and kubernetes-router turned string opts into annotations.
	assert.Equal(t, "team1", ing.Annotations["tsuru.io/app-teamowner"])
	// An opt that the app sets wins over the default.
	assert.Equal(t, "v", ing.Annotations["my-opt"])

	addrs, err := r.Addresses(ctx, app)
	require.NoError(t, err)
	assert.Equal(t, []string{"test.mycloud.com"}, addrs)

	require.NoError(t, r.RemoveBackend(ctx, app))
	_, err = client.NetworkingV1().Ingresses("default").Get(ctx, "kubernetes-router-test-ingress-inst", metav1.GetOptions{})
	assert.Error(t, err)
}

func TestClientsForApp(t *testing.T) {
	oldCluster, oldClient, oldTsuru := servicemanager.Cluster, kubeProv.ClientForConfig, kubeProv.TsuruClientForConfig
	t.Cleanup(func() {
		servicemanager.Cluster, kubeProv.ClientForConfig, kubeProv.TsuruClientForConfig = oldCluster, oldClient, oldTsuru
	})
	servicemanager.Cluster = &provTypes.MockClusterService{
		OnFindByPool: func(provisioner, pool string) (*provTypes.Cluster, error) {
			assert.Equal(t, "kubernetes", provisioner)
			assert.Equal(t, "pool1", pool)
			return &provTypes.Cluster{Name: "c1", Addresses: []string{"https://k8s.example.com"}}, nil
		},
	}
	kubeProv.ClientForConfig = func(*rest.Config) (kubernetes.Interface, error) {
		return fake.NewSimpleClientset(), nil
	}
	kubeProv.TsuruClientForConfig = func(*rest.Config) (tsuruv1clientset.Interface, error) {
		return tsurufake.NewSimpleClientset(&tsuruv1.App{
			ObjectMeta: metav1.ObjectMeta{Name: "myapp", Namespace: "tsuru"},
			Spec:       tsuruv1.AppSpec{NamespaceName: "app-ns"},
		}), nil
	}

	clients, ns, err := realClientsForApp(ctx, &appTypes.App{Name: "myapp", Pool: "pool1"}, 7*time.Second)
	require.NoError(t, err)
	require.NotNil(t, clients)
	assert.Equal(t, "app-ns", ns)
	assert.Equal(t, 7*time.Second, clients.Client.(*kubeProv.ClusterClient).RestConfig().Timeout)
	assert.NotNil(t, clients.DynamicClient)
	assert.NotNil(t, clients.RESTMapper)
}

func ensureTestBackend(svc fakeService, opts map[string]any, cnames ...string) error {
	return svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts:     opts,
		CNames:   cnames,
		Prefixes: []router.BackendPrefix{{Target: map[string]string{"service": "test-web", "namespace": "default"}}},
	})
}

func failOn(verb, resource string) ktesting.ReactionFunc {
	return func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New(verb + " " + resource + " failed")
	}
}

func TestEnsureBackendUpdateAddsNoTLS(t *testing.T) {
	svc := createFakeService(false)
	require.NoError(t, ensureTestBackend(svc, nil))
	require.NoError(t, ensureTestBackend(svc, map[string]any{"my-opt": "v"}))

	ing, err := svc.Client.NetworkingV1().Ingresses("default").Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "v", ing.Annotations["my-opt"])
	assert.Empty(t, ing.Spec.TLS)
}

func TestEnsureBackendUpdateError(t *testing.T) {
	svc := createFakeService(false)
	require.NoError(t, ensureTestBackend(svc, nil))
	svc.Client.(*fake.Clientset).PrependReactor("update", "ingresses", failOn("update", "ingresses"))

	err := ensureTestBackend(svc, map[string]any{"my-opt": "v"})
	assert.ErrorContains(t, err, "update ingresses failed")
}

func TestEnsureBackendFrozenCName(t *testing.T) {
	svc := createFakeService(false)
	require.NoError(t, ensureTestBackend(svc, nil, "test.io"))
	ingresses := svc.Client.NetworkingV1().Ingresses("default")
	cnameIng, err := ingresses.Get(ctx, "kubernetes-router-cname-test.io", metav1.GetOptions{})
	require.NoError(t, err)
	cnameIng.Annotations[AnnotationFreeze] = "true"
	_, err = ingresses.Update(ctx, cnameIng, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.NoError(t, ensureTestBackend(svc, map[string]any{"route": "/api"}, "test.io"))

	ing, err := ingresses.Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "/api", ing.Spec.Rules[0].HTTP.Paths[0].Path)
	cnameIng, err = ingresses.Get(ctx, "kubernetes-router-cname-test.io", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "", cnameIng.Spec.Rules[0].HTTP.Paths[0].Path)
}

func TestEnsureBackendRemoveCNameError(t *testing.T) {
	svc := createFakeService(false)
	require.NoError(t, ensureTestBackend(svc, nil, "test.io"))
	svc.Client.(*fake.Clientset).PrependReactor("delete", "ingresses", failOn("delete", "ingresses"))

	err := ensureTestBackend(svc, nil)
	assert.ErrorContains(t, err, `could not remove CName: "test.io": delete ingresses failed`)
}

func TestEnsureBackendCertificateDeleteError(t *testing.T) {
	svc := createFakeService(false)
	require.NoError(t, ensureTestBackend(svc, nil, "test.io"))
	svc.DynamicClient.(*fakedynamic.FakeDynamicClient).PrependReactor("delete", "certificates", failOn("delete", "certificates"))

	err := ensureTestBackend(svc, nil, "test.io")
	assert.ErrorContains(t, err, `could not ensure CName: "test.io": delete certificates failed`)
}

func TestGetCertificateReturnsSecretData(t *testing.T) {
	svc := createFakeService(false)
	_, err := svc.Client.CoreV1().Secrets("default").Create(ctx, &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: svc.secretName("test", "test.io")},
		Data:       map[string][]byte{"tls.crt": []byte("Certz")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	cert, err := svc.GetCertificate(ctx, appFor("test"), "test.io")
	require.NoError(t, err)
	assert.Equal(t, "Certz", cert)
}

func TestGetBackendStatus(t *testing.T) {
	svc := createFakeService(false)
	app := appFor("test")
	notReady := func(detail string) router.RouterBackendStatus {
		return router.RouterBackendStatus{Status: router.BackendStatusNotReady, Detail: detail}
	}

	status, err := svc.GetBackendStatus(ctx, app)
	require.NoError(t, err)
	assert.Equal(t, notReady("waiting for deploy"), status)

	ingresses := svc.Client.NetworkingV1().Ingresses("default")
	ing, err := ingresses.Create(ctx, &networkingV1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Name: "kubernetes-router-test-ingress", Namespace: "default", UID: "uid1"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = svc.Client.CoreV1().Events("default").Create(ctx, &v1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: "e1", Namespace: "default", CreationTimestamp: metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))},
		Reason:     "Sync",
		Type:       "Warning",
		Message:    "no address",
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	eventDetail := "2026-01-02T03:04:05Z - Warning - no address\n"

	tests := []struct {
		lb       []networkingV1.IngressLoadBalancerIngress
		expected router.RouterBackendStatus
	}{
		{nil, notReady(eventDetail)},
		{[]networkingV1.IngressLoadBalancerIngress{{}}, notReady(eventDetail)},
		{[]networkingV1.IngressLoadBalancerIngress{{IP: "10.0.0.1"}}, router.RouterBackendStatus{Status: router.BackendStatusReady}},
		{[]networkingV1.IngressLoadBalancerIngress{{Hostname: "lb.example.com"}}, router.RouterBackendStatus{Status: router.BackendStatusReady}},
	}
	for _, tt := range tests {
		ing.Status.LoadBalancer.Ingress = tt.lb
		ing, err = ingresses.UpdateStatus(ctx, ing, metav1.UpdateOptions{})
		require.NoError(t, err)
		status, err = svc.GetBackendStatus(ctx, app)
		require.NoError(t, err)
		assert.Equal(t, tt.expected, status)
	}

	ing.Status.LoadBalancer.Ingress = nil
	_, err = ingresses.UpdateStatus(ctx, ing, metav1.UpdateOptions{})
	require.NoError(t, err)
	svc.Client.(*fake.Clientset).PrependReactor("list", "events", failOn("list", "events"))
	status, err = svc.GetBackendStatus(ctx, app)
	assert.ErrorContains(t, err, "list events failed")
	assert.Equal(t, notReady(""), status)
}

func TestGetInfo(t *testing.T) {
	r := &ingressRouter{OptsAsAnnotations: map[string]string{"my-opt": "example.com/my-opt"}}
	info, err := r.GetInfo(ctx)
	require.NoError(t, err)
	assert.Equal(t, "Ingress class for the Ingress object", info["class"])
	assert.Equal(t, "example.com/my-opt", info["my-opt"])
}

func TestGetCertManagerIssuerDataExternal(t *testing.T) {
	svc := createFakeService(false)
	gvk := schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "MyIssuer"}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{gvk.GroupVersion()})
	mapper.Add(gvk, meta.RESTScopeNamespace)
	svc.RESTMapper = mapper

	_, err := svc.getCertManagerIssuerData(ctx, "name.kind", "default")
	assert.ErrorContains(t, err, "invalid external issuer: name.kind")
	_, err = svc.getCertManagerIssuerData(ctx, "missing.MyIssuer.example.com", "default")
	assert.ErrorContains(t, err, "external issuer missing.MyIssuer.example.com not found")

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetName("mine")
	_, err = svc.DynamicClient.Resource(gvk.GroupVersion().WithResource("myissuers")).Namespace("default").Create(ctx, obj, metav1.CreateOptions{})
	require.NoError(t, err)
	data, err := svc.getCertManagerIssuerData(ctx, "mine.MyIssuer.example.com", "default")
	require.NoError(t, err)
	assert.Equal(t, CertManagerIssuerData{
		name:       "mine",
		kind:       "MyIssuer",
		group:      "example.com",
		issuerType: certManagerIssuerTypeExternalIssuer,
	}, data)
}

func TestIngressHasChangesLabelsAndAnnotations(t *testing.T) {
	newIng := func(label, annotation string) *networkingV1.Ingress {
		return &networkingV1.Ingress{ObjectMeta: metav1.ObjectMeta{
			Labels:      map[string]string{"l": label},
			Annotations: map[string]string{"a": annotation},
		}}
	}
	assert.False(t, ingressHasChanges(newIng("1", "1"), newIng("1", "1")))
	assert.True(t, ingressHasChanges(newIng("1", "1"), newIng("2", "1")))
	assert.True(t, ingressHasChanges(newIng("1", "1"), newIng("1", "2")))
}

func TestHashedResourceNameLimit(t *testing.T) {
	r := &ingressRouter{}
	name := strings.Repeat("a", 253)
	assert.Equal(t, name, r.hashedResourceName(name))
	hashed := r.hashedResourceName(name + "a")
	assert.Len(t, hashed, 253)
	assert.NotEqual(t, name, hashed)
}

func TestGetBackendTargetsEmpty(t *testing.T) {
	_, err := getBackendTargets(nil, true)
	assert.Equal(t, ErrNoBackendTarget, err)
	// Without a default target, EnsureBackend has no service to own the Ingress.
	_, err = getBackendTargets([]router.BackendPrefix{{Prefix: "web.process", Target: map[string]string{"service": "test-web"}}}, true)
	assert.Equal(t, ErrNoBackendTarget, err)
}

func TestParseOptsDefaultWithoutValue(t *testing.T) {
	o, err := parseIngressOpts(nil, []string{"flag", "route=/api"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"flag": ""}, o.AdditionalOpts)
	assert.Equal(t, "/api", o.Route)
}

func TestCreateLBRouterConfig(t *testing.T) {
	r, err := createLBRouter("r1", router.ConfigGetterFromData(map[string]any{
		"instance":          "inst",
		"k8s-timeout":       "3s",
		"k8s-labels":        map[string]any{"l1": "v1"},
		"k8s-annotations":   map[string]any{"a1": "v1"},
		"opts-to-label":     map[string]any{"my-opt": "my-label"},
		"opts-to-label-doc": map[string]any{"my-opt": "My option."},
		"pool-labels":       map[string]any{"pool1": map[string]any{"env": "dev"}},
		"default-opts":      map[string]any{"exposed-port": "8080", "expose-all-ports": "true"},
	}))
	require.NoError(t, err)
	lb := r.(*lbRouter)
	assert.Equal(t, "r1", lb.GetName())
	assert.Equal(t, "kubernetes-loadbalancer", lb.GetType())
	assert.Equal(t, "inst", lb.instance)
	assert.Equal(t, 3*time.Second, lb.timeout)
	assert.Equal(t, map[string]string{"l1": "v1"}, lb.Labels)
	assert.Equal(t, map[string]string{"a1": "v1"}, lb.Annotations)
	assert.Equal(t, map[string]string{"my-opt": "my-label"}, lb.OptsAsLabels)
	assert.Equal(t, map[string]map[string]string{"pool1": {"env": "dev"}}, lb.PoolLabels)
	assert.Equal(t, []string{"expose-all-ports=true", "exposed-port=8080"}, lb.defaultOpts)
	_, ok := r.(router.TLSRouter)
	assert.False(t, ok)

	info, err := r.GetInfo(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"exposed-port":     "Port to be exposed by the Load Balancer. Defaults to 80.",
		"expose-all-ports": "Expose all ports used by application in the Load Balancer. Defaults to false.",
		"my-opt":           "My option.",
	}, info)
}

func TestCreateLBRouterInvalidConfig(t *testing.T) {
	_, err := createLBRouter("r1", router.ConfigGetterFromData(map[string]any{"pool-labels": "a=b"}))
	assert.ErrorContains(t, err, "invalid pool-labels configuration")
	_, err = createLBRouter("r1", router.ConfigGetterFromData(map[string]any{"pool-labels": map[string]any{"pool1": "a=b"}}))
	assert.ErrorContains(t, err, "invalid pool-labels:pool1 configuration")
	_, err = createLBRouter("r1", router.ConfigGetterFromData(map[string]any{"opts-to-label": "a=b"}))
	assert.ErrorContains(t, err, "invalid opts-to-label configuration")
}

func TestLBRouterEnsureBackendWithInstanceAndDefaultOpts(t *testing.T) {
	client := fake.NewSimpleClientset()
	require.NoError(t, createAppWebService(client, "default", "test"))
	withClients(&clusterClients{Client: client})

	r, err := createLBRouter("r1", router.ConfigGetterFromData(map[string]any{
		"instance":      "inst",
		"opts-to-label": map[string]any{"my-opt": "my-label"},
		"pool-labels":   map[string]any{"pool1": map[string]any{"env": "dev"}, "pool2": map[string]any{"env": "prod"}},
		"default-opts":  map[string]any{"exposed-port": "8080", "my-opt": "default"},
	}))
	require.NoError(t, err)
	app := &appTypes.App{Name: "test", Pool: "pool1", TeamOwner: "team1", Teams: []string{"team1"}}
	err = r.EnsureBackend(ctx, app, router.EnsureBackendOpts{
		Team:     "team1",
		Opts:     map[string]any{"my-opt": "v"},
		Prefixes: []router.BackendPrefix{{Target: map[string]string{"service": "test-web", "namespace": "default"}}},
	})
	require.NoError(t, err)

	svc, err := client.CoreV1().Services("default").Get(ctx, "test-router-lb-inst", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"tsuru.io/app-name":                      "test",
		"tsuru.io/app-team":                      "team1",
		"tsuru.io/app-pool":                      "pool1",
		"tsuru.io/router-lb":                     "true",
		"tsuru.io/external-controller":           "true",
		"router.tsuru.io/base-service-name":      "test-web",
		"router.tsuru.io/base-service-namespace": "default",
		"env":                                    "dev",
		// An opt that the app sets wins over the default.
		"my-label": "v",
	}, svc.Labels)
	assert.Equal(t, map[string]string{
		// router/api sent the pool and the team owner as opts.
		"tsuru.io/app-teamowner": "team1",
		"router.tsuru.io/opts":   `{"Pool":"pool1","ExposedPort":"8080","AdditionalOpts":{"my-opt":"v","tsuru.io/app-teamowner":"team1"},"HeaderOpts":["exposed-port=8080","my-opt=default"]}`,
	}, svc.Annotations)
	assert.Equal(t, int32(8080), svc.Spec.Ports[0].Port)

	status, err := r.GetBackendStatus(ctx, app)
	require.NoError(t, err)
	assert.Equal(t, router.BackendStatusNotReady, status.Status)

	svc.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "10.0.0.1"}}
	_, err = client.CoreV1().Services("default").UpdateStatus(ctx, svc, metav1.UpdateOptions{})
	require.NoError(t, err)
	addrs, err := r.Addresses(ctx, app)
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.1:8080"}, addrs)

	require.NoError(t, r.RemoveBackend(ctx, app))
	_, err = client.CoreV1().Services("default").Get(ctx, "test-router-lb-inst", metav1.GetOptions{})
	assert.Error(t, err)
}
