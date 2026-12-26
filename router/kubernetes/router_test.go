// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package kubernetes

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tsuru/tsuru/router"
	appTypes "github.com/tsuru/tsuru/types/app"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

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
	assert.Equal(t, defaultTimeout, ir.timeout)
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
