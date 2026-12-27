// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package kubernetes

// Ported from github.com/tsuru/kubernetes-router (kubernetes/ingress_test.go).
// The expected objects are unchanged: they are the contract that this router
// creates the same objects as kubernetes-

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tsuru/tsuru/router"
	appTypes "github.com/tsuru/tsuru/types/app"
	v1 "k8s.io/api/core/v1"
	networkingV1 "k8s.io/api/networking/v1"

	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// fakeService gives the tests the router and the fake clients of its cluster.
type fakeService struct {
	*ingressRouter
	*appCluster
}

func createFakeService(useIngressClassName bool) fakeService {
	client := fake.NewSimpleClientset()
	err := createAppWebService(client, "default", "test")
	if err != nil {
		panic(err)
	}

	return fakeService{
		ingressRouter: &ingressRouter{
			UseIngressClassName: useIngressClassName,
			DomainSuffix:        "mycloud.com",
		},
		appCluster: &appCluster{
			namespace: "default",
			clusterClients: withClients(&clusterClients{
				Client:        client,
				DynamicClient: newFakeDynamicClient(),
			}),
		},
	}
}

func createAppWebService(client kubernetes.Interface, namespace, appName string) error {
	_, err := client.CoreV1().Services(namespace).Create(context.TODO(), &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: appName + "-web",
		},
		Spec: v1.ServiceSpec{
			Selector: map[string]string{
				"tsuru.io/app-name":    appName,
				"tsuru.io/app-process": "web",
			},
			Ports: []v1.ServicePort{
				{
					Protocol:   "TCP",
					Port:       defaultServicePort,
					TargetPort: intstr.FromInt(defaultServicePort),
				},
			},
		},
	}, metav1.CreateOptions{})

	return err
}

var ctx = context.Background()

func appFor(appName string) *appTypes.App {
	return &appTypes.App{Name: appName}
}

// withClients makes forApp return c, in place of the clients of a real
// cluster, and resets the app namespaces.
func withClients(c *clusterClients) *clusterClients {
	appNamespaces = map[string]string{}
	clientsForApp = func(_ context.Context, app *appTypes.App, _ time.Duration) (*clusterClients, string, error) {
		if ns, ok := appNamespaces[app.Name]; ok {
			return c, ns, nil
		}
		return c, "default", nil
	}
	return c
}

type CertData struct {
	Certificate string
	Key         string
}

const defaultServicePort = 8888

// appNamespaces holds the namespace of the apps that a test created with
// createApp. Other apps are in the default namespace.
var appNamespaces = map[string]string{}

func createApp(app string, namespace string) {
	appNamespaces[app] = namespace
}

func newFakeDynamicClient() dynamic.Interface {
	return fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		certificatesGVR:   "CertificateList",
		issuersGVR:        "IssuerList",
		clusterIssuersGVR: "ClusterIssuerList",
	})
}

func certManagerObject(kind, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("cert-manager.io/v1")
	u.SetKind(kind)
	u.SetName(name)
	return u
}

func createCertManagerIssuer(client dynamic.Interface, namespace, name string) error {
	_, err := client.Resource(issuersGVR).Namespace(namespace).Create(context.TODO(), certManagerObject("Issuer", name), metav1.CreateOptions{})
	return err
}

func createCertManagerClusterIssuer(client dynamic.Interface, name string) error {
	_, err := client.Resource(clusterIssuersGVR).Create(context.TODO(), certManagerObject("ClusterIssuer", name), metav1.CreateOptions{})
	return err
}

func TestSecretName(t *testing.T) {
	svc := createFakeService(false)
	appName := "tsuru-dashboard"
	certName := "bigerdomain1234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901.cloud.evenbiiiiiiiiigerrrrr.com"
	sName := svc.secretName(appName, certName)
	assert.Equal(t, "kr-tsuru-dashboard-bigerdomain12345678901234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456-237e76c831bb200d", sName)
	appName = "tsuru-dashboard"
	certName = "domain.com"
	sName = svc.secretName(appName, certName)
	assert.Equal(t, "kr-tsuru-dashboard-domain.com", sName)
	svc2 := createFakeService(false)
	svc2.instance = "custom1"
	appName = "tsuru-dashboard"
	certName = "domain.com"
	sName = svc2.secretName(appName, certName)
	assert.Equal(t, "kr-tsuru-dashboard-domain.com-custom1", sName)
}

func TestIngressEnsure(t *testing.T) {
	svc := createFakeService(false)
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{},
		Team: "default",
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
	ingressFound, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress := defaultIngress("test", "default")
	expectedIngress.Labels["controller"] = "my-controller"
	expectedIngress.Labels["XPTO"] = "true"
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"
	expectedIngress.Annotations["ann1"] = "val1"
	expectedIngress.Annotations["ann2"] = "val2"

	assert.Equal(t, expectedIngress, ingressFound)
}

func TestIngressEnsureWithMultipleBackends(t *testing.T) {
	client := fake.NewSimpleClientset()
	err := createAppWebService(client, "default", "test")
	require.NoError(t, err)
	_, err = client.CoreV1().Services("default").Create(context.TODO(), &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test" + "-web" + "-v1",
		},
		Spec: v1.ServiceSpec{
			Selector: map[string]string{
				"tsuru.io/app-name":    "test",
				"tsuru.io/app-process": "web",
			},
			Ports: []v1.ServicePort{
				{
					Protocol:   "TCP",
					Port:       defaultServicePort,
					TargetPort: intstr.FromInt(defaultServicePort),
				},
			},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	ingressService := ingressRouter{}
	withClients(&clusterClients{Client: client})

	ingressService.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	ingressService.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err = ingressService.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"all-prefixes": "true",
		},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
			{
				Prefix: "v1.version",
				Target: map[string]string{"service": "test-web-v1", "namespace": "default"},
			},
			{
				Prefix: "my_process.process",
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
	ingressFound, err := client.NetworkingV1().Ingresses("default").Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)

	pathType := networkingV1.PathTypeImplementationSpecific
	expectedIngressRules := []networkingV1.IngressRule{
		{
			Host: "test" + ".",
			IngressRuleValue: networkingV1.IngressRuleValue{
				HTTP: &networkingV1.HTTPIngressRuleValue{
					Paths: []networkingV1.HTTPIngressPath{
						{
							Path:     "",
							PathType: &pathType,
							Backend: networkingV1.IngressBackend{
								Service: &networkingV1.IngressServiceBackend{
									Name: "test-web",
									Port: networkingV1.ServiceBackendPort{
										Number: defaultServicePort,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			Host: "my-process." + "process." + "test.",
			IngressRuleValue: networkingV1.IngressRuleValue{
				HTTP: &networkingV1.HTTPIngressRuleValue{
					Paths: []networkingV1.HTTPIngressPath{
						{
							Path:     "",
							PathType: &pathType,
							Backend: networkingV1.IngressBackend{
								Service: &networkingV1.IngressServiceBackend{
									Name: "test-web",
									Port: networkingV1.ServiceBackendPort{
										Number: defaultServicePort,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			Host: "v1." + "version." + "test.",
			IngressRuleValue: networkingV1.IngressRuleValue{
				HTTP: &networkingV1.HTTPIngressRuleValue{
					Paths: []networkingV1.HTTPIngressPath{
						{
							Path:     "",
							PathType: &pathType,
							Backend: networkingV1.IngressBackend{
								Service: &networkingV1.IngressServiceBackend{
									Name: "test-web-v1",
									Port: networkingV1.ServiceBackendPort{
										Number: defaultServicePort,
									},
								},
							},
						},
					},
				},
			},
		},
	}

	assert.ElementsMatch(t, expectedIngressRules, ingressFound.Spec.Rules)
}

func TestIngressEnsureWithMultipleBackendsWithTLS(t *testing.T) {
	client := fake.NewSimpleClientset()
	err := createAppWebService(client, "default", "test")
	require.NoError(t, err)
	_, err = client.CoreV1().Services("default").Create(context.TODO(), &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test" + "-web" + "-v1",
		},
		Spec: v1.ServiceSpec{
			Selector: map[string]string{
				"tsuru.io/app-name":    "test",
				"tsuru.io/app-process": "web",
			},
			Ports: []v1.ServicePort{
				{
					Protocol:   "TCP",
					Port:       defaultServicePort,
					TargetPort: intstr.FromInt(defaultServicePort),
				},
			},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	ingressService := ingressRouter{}
	withClients(&clusterClients{Client: client})

	ingressService.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	ingressService.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err = ingressService.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"all-prefixes": "true",
			"tls-acme":     "true",
		},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
			{
				Prefix: "v1.version",
				Target: map[string]string{"service": "test-web-v1", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
	ingressFound, err := client.NetworkingV1().Ingresses("default").Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngressTLS := []networkingV1.IngressTLS{
		{
			Hosts:      []string{"test."},
			SecretName: "kr-test-test.",
		},
		{
			Hosts:      []string{"v1.version.test."},
			SecretName: "kr-test-v1.version.test.",
		},
	}

	assert.ElementsMatch(t, expectedIngressTLS, ingressFound.Spec.TLS)
}

func TestIngressEnsureWithCNames(t *testing.T) {
	svc := createFakeService(false)
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"tsuru.io/some-annotation":       "true",
			"cert-manager.io/cluster-issuer": "letsencrypt-prod",
			"route":                          "/admin",
		},
		CNames: []string{"test.io", "www.test.io"},
		Team:   "default",
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
			{
				Prefix: "subscriber",
				Target: map[string]string{"service": "test-subscriber", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
	foundIngress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress := defaultIngress("test", "default")
	pathType := networkingV1.PathTypeImplementationSpecific

	expectedIngress.Spec.Rules[0].HTTP.Paths[0].Path = "/admin"
	expectedIngress.Labels["controller"] = "my-controller"
	expectedIngress.Labels["XPTO"] = "true"
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"
	expectedIngress.Annotations["ann1"] = "val1"
	expectedIngress.Annotations["ann2"] = "val2"
	expectedIngress.Annotations["router.tsuru.io/cnames"] = "test.io,www.test.io"
	expectedIngress.Annotations["tsuru.io/some-annotation"] = "true"

	assert.Equal(t, expectedIngress, foundIngress)

	foundIngress, err = svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-cname-test.io", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress.Name = "kubernetes-router-cname-test.io"
	expectedIngress.Labels["router.tsuru.io/is-cname-ingress"] = "true"
	expectedIngress.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion:         "networking.k8s.io/v1",
			Kind:               "Ingress",
			Name:               "kubernetes-router-test-ingress",
			Controller:         new(true),
			BlockOwnerDeletion: new(true),
		},
	}
	delete(expectedIngress.Annotations, "router.tsuru.io/cnames")
	delete(expectedIngress.Annotations, "cert-manager.io/cluster-issuer") // cert-manager.io/cluster-issuer is not allowed on cname ingress when acme is disabled

	expectedIngress.Spec.Rules[0] = networkingV1.IngressRule{
		Host: "test.io",
		IngressRuleValue: networkingV1.IngressRuleValue{
			HTTP: &networkingV1.HTTPIngressRuleValue{
				Paths: []networkingV1.HTTPIngressPath{
					{
						Path:     "/admin",
						PathType: &pathType,
						Backend: networkingV1.IngressBackend{
							Service: &networkingV1.IngressServiceBackend{
								Name: "test-web",
								Port: networkingV1.ServiceBackendPort{
									Number: defaultServicePort,
								},
							},
						},
					},
				},
			},
		},
	}

	assert.Equal(t, expectedIngress, foundIngress)

	foundIngress, err = svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-cname-www.test.io", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress.Name = "kubernetes-router-cname-www.test.io"
	expectedIngress.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion:         "networking.k8s.io/v1",
			Kind:               "Ingress",
			Name:               "kubernetes-router-test-ingress",
			Controller:         new(true),
			BlockOwnerDeletion: new(true),
		},
	}
	expectedIngress.Spec.Rules[0] = networkingV1.IngressRule{
		Host: "www.test.io",
		IngressRuleValue: networkingV1.IngressRuleValue{
			HTTP: &networkingV1.HTTPIngressRuleValue{
				Paths: []networkingV1.HTTPIngressPath{
					{
						Path:     "/admin",
						PathType: &pathType,
						Backend: networkingV1.IngressBackend{
							Service: &networkingV1.IngressServiceBackend{
								Name: "test-web",
								Port: networkingV1.ServiceBackendPort{
									Number: defaultServicePort,
								},
							},
						},
					},
				},
			},
		},
	}
	delete(expectedIngress.Annotations, "cert-manager.io/cluster-issuer") // cert-manager.io/cluster-issuer is not allowed on cname ingress
	assert.Equal(t, expectedIngress, foundIngress)

	// test removing www.test.io
	err = svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"route": "/admin",
		},
		CNames: []string{"test.io"},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
			{
				Prefix: "subscriber",
				Target: map[string]string{"service": "test-subscriber", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)

	_, err = svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-cname-www.test.io", metav1.GetOptions{})
	require.True(t, k8sErrors.IsNotFound(err))

	// test removing all cnames
	err = svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"route": "/admin",
		},
		CNames: []string{},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
			{
				Prefix: "subscriber",
				Target: map[string]string{"service": "test-subscriber", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)

	_, err = svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-cname-test.io", metav1.GetOptions{})
	require.True(t, k8sErrors.IsNotFound(err))

	foundIngress, err = svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)

	assert.Equal(t, foundIngress.Annotations[AnnotationsCNames], "")
}

func TestIngressEnsureWithTags(t *testing.T) {
	svc := createFakeService(false)
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"tsuru.io/some-annotation":       "true",
			"cert-manager.io/cluster-issuer": "letsencrypt-prod",
			"route":                          "/admin",
		},
		Tags: []string{"test.io", "product=myproduct"},
		Team: "default",
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
			{
				Prefix: "subscriber",
				Target: map[string]string{"service": "test-subscriber", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
	foundIngress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress := defaultIngress("test", "default")

	expectedIngress.Spec.Rules[0].HTTP.Paths[0].Path = "/admin"
	expectedIngress.Labels["controller"] = "my-controller"
	expectedIngress.Labels["XPTO"] = "true"
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"
	expectedIngress.Labels["tsuru.io/custom-tag-product"] = "myproduct"
	expectedIngress.Annotations["ann1"] = "val1"
	expectedIngress.Annotations["ann2"] = "val2"
	expectedIngress.Annotations["tsuru.io/some-annotation"] = "true"

	assert.Equal(t, expectedIngress, foundIngress)
}

func TestIngressEnsureRemoveCertAnnotations(t *testing.T) {
	svc := createFakeService(false)

	certificate := certManagerObject("Certificate", "kr-test-test.io")
	certificate.Object["spec"] = map[string]any{"commonName": "test.io"}
	svc.DynamicClient.Resource(certificatesGVR).Namespace(svc.namespace).Create(context.TODO(), certificate, metav1.CreateOptions{})

	createCertManagerIssuer(svc.DynamicClient, svc.namespace, "letsencrypt")

	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts:   map[string]any{},
		Team:   "default",
		CNames: []string{"test.io"},
		CertIssuers: map[string]string{
			"test.io": "letsencrypt",
		},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
	foundIngress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-cname-test.io", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress := defaultIngress("test", "default")
	expectedIngress.ObjectMeta.Name = "kubernetes-router-cname-test.io"
	expectedIngress.ObjectMeta.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion:         "networking.k8s.io/v1",
			Kind:               "Ingress",
			Name:               "kubernetes-router-test-ingress",
			Controller:         new(true),
			BlockOwnerDeletion: new(true),
		},
	}
	expectedIngress.Labels["controller"] = "my-controller"
	expectedIngress.Labels["XPTO"] = "true"
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"
	expectedIngress.Labels["router.tsuru.io/is-cname-ingress"] = "true"
	expectedIngress.Annotations["ann1"] = "val1"
	expectedIngress.Annotations["ann2"] = "val2"
	expectedIngress.Annotations["cert-manager.io/common-name"] = "test.io"
	expectedIngress.Annotations["cert-manager.io/issuer"] = "letsencrypt"
	expectedIngress.Spec.Rules[0].Host = "test.io"
	expectedIngress.Spec.TLS = []networkingV1.IngressTLS{
		{
			Hosts:      []string{"test.io"},
			SecretName: "kr-test-test.io",
		},
	}

	assert.Equal(t, expectedIngress, foundIngress)

	cert, err := svc.DynamicClient.Resource(certificatesGVR).Namespace(svc.namespace).Get(context.TODO(), "kr-test-test.io", metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotNil(t, cert)

	err = svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts:        map[string]any{},
		Team:        "default",
		CNames:      []string{"test.io"},
		CertIssuers: nil, // drop certIssuers
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})

	require.NoError(t, err)
	foundIngress, err = svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-cname-test.io", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress = defaultIngress("test", "default")
	expectedIngress.ObjectMeta.Name = "kubernetes-router-cname-test.io"
	expectedIngress.ObjectMeta.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion:         "networking.k8s.io/v1",
			Kind:               "Ingress",
			Name:               "kubernetes-router-test-ingress",
			Controller:         new(true),
			BlockOwnerDeletion: new(true),
		},
	}
	expectedIngress.Labels["controller"] = "my-controller"
	expectedIngress.Labels["XPTO"] = "true"
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"
	expectedIngress.Labels["router.tsuru.io/is-cname-ingress"] = "true"
	expectedIngress.Annotations["ann1"] = "val1"
	expectedIngress.Annotations["ann2"] = "val2"
	delete(expectedIngress.Annotations, "cert-manager.io/common-name")
	delete(expectedIngress.Annotations, "cert-manager.io/issuer")
	expectedIngress.Spec.Rules[0].Host = "test.io"
	expectedIngress.Spec.TLS = nil

	assert.Equal(t, expectedIngress, foundIngress)

	cert, err = svc.DynamicClient.Resource(certificatesGVR).Namespace(svc.namespace).Get(context.TODO(), "kr-test-test.io", metav1.GetOptions{})
	require.True(t, k8sErrors.IsNotFound(err))
	assert.Nil(t, cert)

}

func TestIngressEnsureHTTPOnly(t *testing.T) {
	svc := createFakeService(false)

	createCertManagerIssuer(svc.DynamicClient, svc.namespace, "letsencrypt")

	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"http-only": "true",
		},
		Team:   "default",
		CNames: []string{"test.io"},
		CertIssuers: map[string]string{
			"test.io": "letsencrypt",
		},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)

	expectedIngress := defaultIngress("test", "default")
	expectedIngress.ObjectMeta.Name = "kubernetes-router-cname-test.io"
	expectedIngress.ObjectMeta.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion:         "networking.k8s.io/v1",
			Kind:               "Ingress",
			Name:               "kubernetes-router-test-ingress",
			Controller:         new(true),
			BlockOwnerDeletion: new(true),
		},
	}
	expectedIngress.Labels["controller"] = "my-controller"
	expectedIngress.Labels["XPTO"] = "true"
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"
	expectedIngress.Labels["router.tsuru.io/is-cname-ingress"] = "true"
	expectedIngress.Annotations["ann1"] = "val1"
	expectedIngress.Annotations["ann2"] = "val2"
	delete(expectedIngress.Annotations, "cert-manager.io/common-name")
	delete(expectedIngress.Annotations, "cert-manager.io/issuer")
	expectedIngress.Spec.Rules[0].Host = "test.io"
	expectedIngress.Spec.TLS = nil

	foundIngress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-cname-test.io", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, expectedIngress, foundIngress)
}

func TestEnsureCertManagerIssuer(t *testing.T) {
	svc := createFakeService(false)

	createCertManagerIssuer(svc.DynamicClient, svc.namespace, "letsencrypt")
	createCertManagerClusterIssuer(svc.DynamicClient, "letsencrypt-cluster")

	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"tls-acme": "true",
		},
		CNames: []string{"test.io", "www.test.io"},
		CertIssuers: map[string]string{
			"test.io":     "letsencrypt",
			"www.test.io": "letsencrypt-cluster",
		},
		Team: "default",
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)

	foundIngress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-cname-test.io", metav1.GetOptions{})
	require.NoError(t, err)

	foundIngress2, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-cname-www.test.io", metav1.GetOptions{})
	require.NoError(t, err)

	assert.Equal(t, foundIngress.Annotations[certManagerCommonName], "test.io")
	assert.Equal(t, foundIngress.Annotations[certManagerIssuerKey], "letsencrypt")

	assert.Equal(t, foundIngress2.Annotations[certManagerCommonName], "www.test.io")
	assert.Equal(t, foundIngress2.Annotations[certManagerClusterIssuerKey], "letsencrypt-cluster")
}

func TestEnsureCertManagerIssuerNotFound(t *testing.T) {
	svc := createFakeService(false)
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"tls-acme": "true",
		},
		CNames: []string{"test.io", "www.test.io"},
		CertIssuers: map[string]string{
			"test.io":     "letsencrypt",
			"www.test.io": "letsencrypt",
		},
		Team: "default",
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})

	// cert-manager issuer not found
	assert.Error(t, err)
	assert.ErrorContains(t, err, fmt.Sprintf(errIssuerNotFound, "letsencrypt"))
}

func TestIngressCreateDefaultClass(t *testing.T) {
	svc := createFakeService(false)
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	svc.IngressClass = "nginx"
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"my-opt": "v1",
		},
		Team: "default",
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
	foundIngress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress := defaultIngress("test", "default")
	expectedIngress.Labels["controller"] = "my-controller"
	expectedIngress.Labels["XPTO"] = "true"
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"
	expectedIngress.Annotations["ann1"] = "val1"
	expectedIngress.Annotations["ann2"] = "val2"
	expectedIngress.Annotations["kubernetes.io/ingress.class"] = "nginx"
	expectedIngress.Annotations["my-opt"] = "v1"

	assert.Equal(t, expectedIngress, foundIngress)
}

func TestIngressEnsureDefaultClassOverride(t *testing.T) {
	svc := createFakeService(false)
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	svc.IngressClass = "nginx"
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"class": "xyz",
		},
		Team: "default",
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
	foundIngress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress := defaultIngress("test", "default")
	expectedIngress.Labels["controller"] = "my-controller"
	expectedIngress.Labels["XPTO"] = "true"
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"
	expectedIngress.Annotations["ann1"] = "val1"
	expectedIngress.Annotations["ann2"] = "val2"
	expectedIngress.Annotations["kubernetes.io/ingress.class"] = "xyz"

	assert.Equal(t, expectedIngress, foundIngress)
}

func TestIngressEnsureIngressClassName(t *testing.T) {
	svc := createFakeService(true)
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	svc.IngressClass = "nginx"
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Team: "default",
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
	foundIngress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress := defaultIngress("test", "default")
	expectedIngress.Labels["controller"] = "my-controller"
	expectedIngress.Labels["XPTO"] = "true"
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"
	expectedIngress.Annotations["ann1"] = "val1"
	expectedIngress.Annotations["ann2"] = "val2"

	expectedIngress.Spec.IngressClassName = &svc.IngressClass

	assert.Equal(t, expectedIngress, foundIngress)
}

func TestIngressEnsureIngressClassNameOverride(t *testing.T) {
	svc := createFakeService(true)
	svc.IngressClass = "nginx"
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"class": "xyz",
		},
		Team: "default",
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
	foundIngress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)

	require.NotNil(t, foundIngress.Spec.IngressClassName)
	assert.Equal(t, "xyz", *foundIngress.Spec.IngressClassName)
	assert.NotContains(t, foundIngress.Annotations, "kubernetes.io/ingress.class")
}

func TestIngressEnsureDefaultPrefix(t *testing.T) {
	svc := createFakeService(false)
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	svc.AnnotationsPrefix = "my.prefix.com"
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"foo1":          "xyz",
			"prefixed/foo2": "abc",
		},
		Team: "default",
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)

	foundIngress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress := defaultIngress("test", "default")
	expectedIngress.Labels["controller"] = "my-controller"
	expectedIngress.Labels["XPTO"] = "true"
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"
	expectedIngress.Annotations["ann1"] = "val1"
	expectedIngress.Annotations["ann2"] = "val2"
	expectedIngress.Annotations["my.prefix.com/foo1"] = "xyz"
	expectedIngress.Annotations["prefixed/foo2"] = "abc"

	assert.Equal(t, expectedIngress, foundIngress)
}

func TestIngressEnsureRemoveAnnotation(t *testing.T) {
	svc := createFakeService(false)
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"ann1-": "",
		},
		Team: "default",
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)

	foundIngress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress := defaultIngress("test", "default")
	expectedIngress.Labels["controller"] = "my-controller"
	expectedIngress.Labels["XPTO"] = "true"
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"
	expectedIngress.Annotations["ann2"] = "val2"

	assert.Equal(t, expectedIngress, foundIngress)
}

func TestIngressCreateDefaultPort(t *testing.T) {
	svc := createFakeService(false)
	createApp("myapp", "custom-namespace")
	err := createAppWebService(svc.Client, svc.namespace, "myapp")
	require.NoError(t, err)

	svc.Client.(*fake.Clientset).PrependReactor("create", "ingresses", func(action ktesting.Action) (bool, runtime.Object, error) {
		newIng, ok := action.(ktesting.UpdateAction).GetObject().(*networkingV1.Ingress)
		if !ok {
			t.Errorf("Error creating ingress.")
		}
		port := newIng.Spec.Rules[0].HTTP.Paths[0].Backend.Service.Port.Number
		require.Equal(t, int32(8888), port)
		return false, nil, nil
	})
	err = svc.EnsureBackend(ctx, appFor("myapp"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"my-opt": "value",
		},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "myapp-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
}

func TestEnsureExistingIngress(t *testing.T) {
	svc := createFakeService(false)
	svcName := "test"
	svcPort := 8000
	resourceVersion := "123"
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}

	svc.Client.(*fake.Clientset).PrependReactor("get", "ingresses", func(action ktesting.Action) (bool, runtime.Object, error) {
		ingress := &networkingV1.Ingress{
			ObjectMeta: metav1.ObjectMeta{
				Name:            svcName,
				ResourceVersion: resourceVersion,
			},
			Spec: networkingV1.IngressSpec{
				DefaultBackend: &networkingV1.IngressBackend{
					Service: &networkingV1.IngressServiceBackend{
						Name: svcName,
						Port: networkingV1.ServiceBackendPort{Number: int32(svcPort)},
					},
				},
			},
		}
		return true, ingress, nil
	})
	svc.Client.(*fake.Clientset).PrependReactor("update", "ingresses", func(action ktesting.Action) (bool, runtime.Object, error) {
		newIng, ok := action.(ktesting.UpdateAction).GetObject().(*networkingV1.Ingress)
		if !ok {
			t.Fatalf("Error updating ingress.")
		}
		if newIng.ObjectMeta.ResourceVersion != resourceVersion {
			t.Errorf("Expected ResourceVersion %q. Got %s", resourceVersion, newIng.ObjectMeta.ResourceVersion)
		}
		if newIng.Spec.DefaultBackend == nil || newIng.Spec.DefaultBackend.Service.Name != svcName || newIng.Spec.DefaultBackend.Service.Port.Number != int32(svcPort) {
			t.Errorf("Expected Backend with name %q and port %d. Got %v", svcName, svcPort, newIng.Spec.DefaultBackend)
		}
		return true, newIng, nil
	})

	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"my-opt": "value",
		},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
}

func TestEnsureExistingIngressWithFreeze(t *testing.T) {
	svc := createFakeService(false)
	svcName := "test"
	svcPort := 8000
	resourceVersion := "123"
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}

	svc.Client.(*fake.Clientset).PrependReactor("get", "ingresses", func(action ktesting.Action) (bool, runtime.Object, error) {
		ingress := &networkingV1.Ingress{
			ObjectMeta: metav1.ObjectMeta{
				Name:            svcName,
				ResourceVersion: resourceVersion,
				Annotations: map[string]string{
					AnnotationFreeze: "true",
				},
			},
			Spec: networkingV1.IngressSpec{
				DefaultBackend: &networkingV1.IngressBackend{
					Service: &networkingV1.IngressServiceBackend{
						Name: svcName,
						Port: networkingV1.ServiceBackendPort{
							Number: int32(svcPort),
						},
					},
				},
			},
		}
		return true, ingress, nil
	})

	called := false
	svc.Client.(*fake.Clientset).PrependReactor("update", "ingresses", func(action ktesting.Action) (bool, runtime.Object, error) {
		called = true
		return true, nil, errors.New("must never called")
	})

	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"my-opt": "value",
		},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
	require.False(t, called)
}

func TestEnsureIngressAppNamespace(t *testing.T) {
	svc := createFakeService(false)
	createApp("app", "custom-namespace")
	err := createAppWebService(svc.Client, svc.namespace, "app")
	require.NoError(t, err)

	err = svc.EnsureBackend(ctx, appFor("app"), router.EnsureBackendOpts{
		Opts: map[string]any{},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "app-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)

	ingressList, err := svc.Client.NetworkingV1().Ingresses("custom-namespace").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)

	assert.Len(t, ingressList.Items, 1)
}

func TestIngressGetAddress(t *testing.T) {
	svc := createFakeService(false)
	svc.DomainSuffix = "apps.example.org"
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)

	addrs, err := svc.Addresses(ctx, appFor("test"))
	require.NoError(t, err)
	assert.Equal(t, []string{"test.apps.example.org"}, addrs)
}
func TestIngressGetAddressWithPort(t *testing.T) {
	svc := createFakeService(false)
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.HTTPPort = 8888
	svc.DomainSuffix = "apps.example.org"
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{

		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)

	addrs, err := svc.Addresses(ctx, appFor("test"))
	require.NoError(t, err)
	assert.Equal(t, []string{"test.apps.example.org:8888"}, addrs)
}
func TestIngressGetAddressWithAddressScheme(t *testing.T) {
	svc := createFakeService(false)
	svc.DomainSuffix = "apps.example.org"
	svc.AddressScheme = "https"
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)

	addrs, err := svc.Addresses(ctx, appFor("test"))
	require.NoError(t, err)
	assert.Equal(t, []string{"https://test.apps.example.org"}, addrs)
}

func TestIngressGetAddressWithAddressSchemeAndPort(t *testing.T) {
	svc := createFakeService(false)
	svc.DomainSuffix = "apps.example.org"
	svc.AddressScheme = "https"
	svc.HTTPPort = 8888
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)

	addrs, err := svc.Addresses(ctx, appFor("test"))
	require.NoError(t, err)
	assert.Equal(t, []string{"https://test.apps.example.org:8888"}, addrs)
}

func TestIngressGetAddressWithPortTLS(t *testing.T) {
	svc := createFakeService(false)
	svc.DomainSuffix = "" // cleaning the precedence of domainSuffix
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.HTTPPort = 8888
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"domain-suffix": "apps.example.org",
			"tls-acme":      "true",
		},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)

	addrs, err := svc.Addresses(ctx, appFor("test"))
	require.NoError(t, err)
	assert.Equal(t, []string{"https://test.apps.example.org"}, addrs)
}
func TestIngressGetAddressTLS(t *testing.T) {
	svc := createFakeService(false)
	svc.DomainSuffix = "" // cleaning the precedence of domainSuffix
	svc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	svc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"domain-suffix": "apps.example.org",
			"tls-acme":      "true",
		},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)

	addrs, err := svc.Addresses(ctx, appFor("test"))
	require.NoError(t, err)
	assert.Equal(t, []string{"https://test.apps.example.org"}, addrs)
}

func TestIngressGetMultipleAddresses(t *testing.T) {
	client := fake.NewSimpleClientset()
	err := createAppWebService(client, "default", "test")
	require.NoError(t, err)
	_, err = client.CoreV1().Services("default").Create(context.TODO(), &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test" + "-web" + "-v1",
		},
		Spec: v1.ServiceSpec{
			Selector: map[string]string{
				"tsuru.io/app-name":    "test",
				"tsuru.io/app-process": "web",
			},
			Ports: []v1.ServicePort{
				{
					Protocol:   "TCP",
					Port:       defaultServicePort,
					TargetPort: intstr.FromInt(defaultServicePort),
				},
			},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	ingressSvc := ingressRouter{}
	withClients(&clusterClients{Client: client})
	ingressSvc.Labels = map[string]string{"controller": "my-controller", "XPTO": "true"}
	ingressSvc.Annotations = map[string]string{"ann1": "val1", "ann2": "val2"}
	err = ingressSvc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"domain-suffix": "apps.example.org",
			"tls-acme":      "true",
			"all-prefixes":  "true",
		},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
			{
				Prefix: "v1.version",
				Target: map[string]string{"service": "test-web-v1", "namespace": "default"},
			},
			{
				Prefix: "my_process.process",
				Target: map[string]string{"service": "test-web-v1", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)

	addrs, err := ingressSvc.Addresses(ctx, appFor("test"))
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"https://my-process.process.test.apps.example.org", "https://v1.version.test.apps.example.org", "https://test.apps.example.org"}, addrs)
}

func TestRemove(t *testing.T) {
	tt := []struct {
		testName      string
		remove        string
		expectedErr   error
		expectedCount int
	}{
		{"success", "test", nil, 0},
		{"ignoresNotFound", "notfound", nil, 1},
	}
	for _, tc := range tt {
		t.Run(tc.testName, func(t *testing.T) {
			svc := createFakeService(false)

			err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
				Prefixes: []router.BackendPrefix{
					{
						Target: map[string]string{"service": "test-web", "namespace": svc.namespace},
					},
				},
			})
			require.NoError(t, err)

			err = svc.RemoveBackend(ctx, appFor(tc.remove))
			assert.Equal(t, tc.expectedErr, err)

			ingressList, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).List(ctx, metav1.ListOptions{})
			require.NoError(t, err)

			assert.Len(t, ingressList.Items, tc.expectedCount)
		})
	}
}

func TestRemoveCertificate(t *testing.T) {
	svc := createFakeService(false)
	err := createAppWebService(svc.Client, svc.namespace, "test-blue")
	require.NoError(t, err)
	err = svc.EnsureBackend(ctx, appFor("test-blue"), router.EnsureBackendOpts{
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-blue-web", "namespace": svc.namespace},
			},
		},
	})
	require.NoError(t, err)
	expectedCert := CertData{Certificate: "Certz", Key: "keyz"}
	err = svc.AddCertificate(ctx, appFor("test-blue"), "test-blue.mycloud.com", expectedCert.Certificate, expectedCert.Key)
	require.NoError(t, err)
	err = svc.RemoveCertificate(ctx, appFor("test-blue"), "test-blue.mycloud.com")
	require.NoError(t, err)
	_, err = svc.Client.CoreV1().Secrets(svc.namespace).Get(ctx, svc.secretName("test-blue", "test-blue.mycloud.com"), metav1.GetOptions{})
	assert.True(t, k8sErrors.IsNotFound(err))
}

func TestRemoveCertificateWithMultipleTLSEntries(t *testing.T) {
	svc := createFakeService(false)
	err := createAppWebService(svc.Client, svc.namespace, "test-blue")
	require.NoError(t, err)
	err = svc.EnsureBackend(ctx, appFor("test-blue"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"all-prefixes": "true",
		},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-blue-web", "namespace": svc.namespace},
			},
			{
				Prefix: "v1.version",
				Target: map[string]string{"service": "test-blue-web", "namespace": svc.namespace},
			},
		},
	})
	require.NoError(t, err)
	cert := CertData{Certificate: "Certz", Key: "keyz"}
	err = svc.AddCertificate(ctx, appFor("test-blue"), "test-blue.mycloud.com", cert.Certificate, cert.Key)
	require.NoError(t, err)
	err = svc.AddCertificate(ctx, appFor("test-blue"), "v1.version.test-blue.mycloud.com", cert.Certificate, cert.Key)
	require.NoError(t, err)

	err = svc.RemoveCertificate(ctx, appFor("test-blue"), "test-blue.mycloud.com")
	require.NoError(t, err)

	ingress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-blue-ingress", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, []networkingV1.IngressTLS{
		{
			Hosts:      []string{"v1.version.test-blue.mycloud.com"},
			SecretName: svc.secretName("test-blue", "v1.version.test-blue.mycloud.com"),
		},
	}, ingress.Spec.TLS)
}

func TestRemoveCertificateACMEHandled(t *testing.T) {
	svc := createFakeService(false)
	err := createAppWebService(svc.Client, svc.namespace, "test-blue")
	require.NoError(t, err)
	err = svc.EnsureBackend(ctx, appFor("test-blue"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"tls-acme": "true",
		},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-blue-web", "namespace": svc.namespace},
			},
		},
	})
	require.NoError(t, err)
	err = svc.RemoveCertificate(ctx, appFor("test-blue"), "test-blue.mycloud.com")
	assert.EqualError(t, err, "cannot remove certificate from ingress kubernetes-router-test-blue-ingress, it is managed by ACME")
}

func TestAddCertificate(t *testing.T) {
	svc := createFakeService(false)
	err := createAppWebService(svc.Client, svc.namespace, "test-blue")
	require.NoError(t, err)
	err = svc.EnsureBackend(ctx, appFor("test-blue"), router.EnsureBackendOpts{
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-blue-web", "namespace": svc.namespace},
			},
		},
	})
	require.NoError(t, err)
	expectedCert := CertData{Certificate: "Certz", Key: "keyz"}
	err = svc.AddCertificate(ctx, appFor("test-blue"), "test-blue.mycloud.com", expectedCert.Certificate, expectedCert.Key)
	require.NoError(t, err)

	certTest := defaultIngress("test-blue.mycloud.com", "default")
	certTest.Spec.TLS = append(certTest.Spec.TLS,
		[]networkingV1.IngressTLS{
			{
				Hosts:      []string{"test-blue.mycloud.com"},
				SecretName: svc.secretName("test-blue", "test-blue.mycloud.com"),
			},
		}...)

	ingress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-blue-ingress", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, certTest.Spec.TLS, ingress.Spec.TLS)
	err = svc.EnsureBackend(ctx, appFor("test-blue"), router.EnsureBackendOpts{
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-blue-web", "namespace": svc.namespace},
			},
		},
	})
	require.NoError(t, err)
	ingress, err = svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-blue-ingress", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, certTest.Spec.TLS, ingress.Spec.TLS)
}

func TestAddCertificateACMEHandled(t *testing.T) {
	svc := createFakeService(false)
	err := createAppWebService(svc.Client, svc.namespace, "test-blue")
	require.NoError(t, err)
	err = svc.EnsureBackend(ctx, appFor("test-blue"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"tls-acme": "true",
		},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-blue-web", "namespace": svc.namespace},
			},
		},
	})
	require.NoError(t, err)
	expectedCert := CertData{Certificate: "Certz", Key: "keyz"}
	err = svc.AddCertificate(ctx, appFor("test-blue"), "test-blue.mycloud.com", expectedCert.Certificate, expectedCert.Key)
	assert.EqualError(t, err, "cannot add certificate to ingress kubernetes-router-test-blue-ingress, it is managed by ACME")

}

func TestAddCertificateWithOverride(t *testing.T) {
	svc := createFakeService(false)
	err := createAppWebService(svc.Client, svc.namespace, "test-blue")
	require.NoError(t, err)
	err = svc.EnsureBackend(ctx, appFor("test-blue"), router.EnsureBackendOpts{
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-blue-web", "namespace": svc.namespace},
			},
		},
	})
	require.NoError(t, err)
	firstCert := CertData{Certificate: "FirstCert", Key: "FirstKey"}
	expectedCert := CertData{Certificate: "Certz", Key: "keyz"}
	err = svc.AddCertificate(ctx, appFor("test-blue"), "test-blue.mycloud.com", firstCert.Certificate, firstCert.Key)
	require.NoError(t, err)

	err = svc.AddCertificate(ctx, appFor("test-blue"), "test-blue.mycloud.com", expectedCert.Certificate, expectedCert.Key)
	require.NoError(t, err)

	secretName := svc.secretName("test-blue", "test-blue.mycloud.com")
	certTest := defaultIngress("test-blue.mycloud.com", "default")
	certTest.Spec.TLS = append(certTest.Spec.TLS,
		[]networkingV1.IngressTLS{
			{
				Hosts:      []string{"test-blue.mycloud.com"},
				SecretName: secretName,
			},
		}...)

	ingress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-blue-ingress", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, certTest.Spec.TLS, ingress.Spec.TLS)

	secret, err := svc.Client.CoreV1().Secrets(svc.namespace).Get(ctx, secretName, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, expectedCert.Certificate, secret.StringData["tls.crt"])
	assert.Equal(t, expectedCert.Key, secret.StringData["tls.key"])
}

func TestAddCertificateWithCName(t *testing.T) {
	svc := createFakeService(false)
	err := createAppWebService(svc.Client, svc.namespace, "test-blue")
	require.NoError(t, err)
	err = svc.EnsureBackend(ctx, appFor("test-blue"), router.EnsureBackendOpts{
		Team: "default",
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-blue-web", "namespace": svc.namespace},
			},
		},
		CNames: []string{"mydomain.com"},
	})
	require.NoError(t, err)

	expectedCert := CertData{Certificate: "Certz", Key: "keyz"}
	err = svc.AddCertificate(ctx, appFor("test-blue"), "mydomain.com", expectedCert.Certificate, expectedCert.Key)
	require.NoError(t, err)

	certTest := defaultIngress("test-blue", "default")
	certTest.Spec.TLS = append(certTest.Spec.TLS,
		[]networkingV1.IngressTLS{
			{
				Hosts:      []string{"mydomain.com"},
				SecretName: svc.secretName("test-blue", "mydomain.com"),
			},
		}...)

	ingress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-cname-mydomain.com", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, certTest.Spec.TLS, ingress.Spec.TLS)

	err = svc.EnsureBackend(ctx, appFor("test-blue"), router.EnsureBackendOpts{
		Team: "default",
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-blue-web", "namespace": svc.namespace},
			},
		},
		CNames: []string{"mydomain.com"},
	})
	require.NoError(t, err)

	ingress, err = svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-cname-mydomain.com", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, certTest.Spec.TLS, ingress.Spec.TLS)

	// Remove the cert
	err = svc.RemoveCertificate(ctx, appFor("test-blue"), "mydomain.com")
	require.NoError(t, err)
	ingress, err = svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-cname-mydomain.com", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Len(t, ingress.Spec.TLS, 0)
}

func TestGetCertificate(t *testing.T) {
	svc := createFakeService(false)
	err := createAppWebService(svc.Client, svc.namespace, "test-blue")
	require.NoError(t, err)
	err = svc.EnsureBackend(ctx, appFor("test-blue"), router.EnsureBackendOpts{
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-blue-web", "namespace": svc.namespace},
			},
		},
	})
	require.NoError(t, err)
	expectedCert := CertData{Certificate: "Certz", Key: "keyz"}
	err = svc.AddCertificate(ctx, appFor("test-blue"), "test-blue.mycloud.com", expectedCert.Certificate, expectedCert.Key)
	require.NoError(t, err)

	certTest := defaultIngress("test-blue", "default")
	certTest.Spec.TLS = append(certTest.Spec.TLS,
		[]networkingV1.IngressTLS{
			{
				Hosts:      []string{"test-blue.mycloud.com"},
				SecretName: svc.secretName("test-blue", "test-blue.mycloud.com"),
			},
		}...)

	ingress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-blue-ingress", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, certTest.Spec.TLS, ingress.Spec.TLS)

	cert, err := svc.GetCertificate(ctx, appFor("test-blue"), "test-blue.mycloud.com")
	require.NoError(t, err)
	assert.Equal(t, "", cert)
}

func TestEnsureWithTLSAndCName(t *testing.T) {
	svc := createFakeService(false)
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"cert-manager.io/cluster-issuer": "letsencrypt-prod",
			"tls-acme":                       "true",
		},
		Team:   "default",
		CNames: []string{"test.io"},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
	foundIngress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress := defaultIngress("test", "default")
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"
	expectedIngress.Annotations["router.tsuru.io/cnames"] = "test.io"
	expectedIngress.Annotations["kubernetes.io/tls-acme"] = "true"
	expectedIngress.Annotations["cert-manager.io/cluster-issuer"] = "letsencrypt-prod"
	expectedIngress.Spec.TLS = []networkingV1.IngressTLS{
		{
			Hosts:      []string{"test.mycloud.com"},
			SecretName: "kr-test-test.mycloud.com",
		},
	}
	assert.Equal(t, expectedIngress, foundIngress)

	foundIngress, err = svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-cname-test.io", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress = defaultIngress("test", "default")
	expectedIngress.Spec.Rules[0].Host = "test.io"
	expectedIngress.Name = "kubernetes-router-cname-test.io"
	expectedIngress.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion:         "networking.k8s.io/v1",
			Kind:               "Ingress",
			Name:               "kubernetes-router-test-ingress",
			Controller:         new(true),
			BlockOwnerDeletion: new(true),
		},
	}
	expectedIngress.Labels["router.tsuru.io/is-cname-ingress"] = "true"
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"

	assert.Equal(t, expectedIngress, foundIngress)
}

func TestEnsureWithTLSAndCNameAndAcmeCName(t *testing.T) {
	svc := createFakeService(false)
	err := svc.EnsureBackend(ctx, appFor("test"), router.EnsureBackendOpts{
		Opts: map[string]any{
			"tls-acme":       "true",
			"tls-acme-cname": "true",
		},
		Team:   "default",
		CNames: []string{"test.io"},
		Prefixes: []router.BackendPrefix{
			{
				Target: map[string]string{"service": "test-web", "namespace": "default"},
			},
		},
	})
	require.NoError(t, err)
	foundIngress, err := svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-test-ingress", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress := defaultIngress("test", "default")
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"
	expectedIngress.Annotations["router.tsuru.io/cnames"] = "test.io"
	expectedIngress.Annotations["kubernetes.io/tls-acme"] = "true"
	expectedIngress.Spec.TLS = []networkingV1.IngressTLS{
		{
			Hosts:      []string{"test.mycloud.com"},
			SecretName: "kr-test-test.mycloud.com",
		},
	}
	assert.Equal(t, expectedIngress, foundIngress)

	foundIngress, err = svc.Client.NetworkingV1().Ingresses(svc.namespace).Get(ctx, "kubernetes-router-cname-test.io", metav1.GetOptions{})
	require.NoError(t, err)

	expectedIngress = defaultIngress("test", "default")
	expectedIngress.Spec.Rules[0].Host = "test.io"
	expectedIngress.Name = "kubernetes-router-cname-test.io"
	expectedIngress.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion:         "networking.k8s.io/v1",
			Kind:               "Ingress",
			Name:               "kubernetes-router-test-ingress",
			Controller:         new(true),
			BlockOwnerDeletion: new(true),
		},
	}
	expectedIngress.Labels["tsuru.io/app-name"] = "test"
	expectedIngress.Labels["tsuru.io/app-team"] = "default"
	expectedIngress.Labels["router.tsuru.io/is-cname-ingress"] = "true"
	expectedIngress.Annotations["kubernetes.io/tls-acme"] = "true"

	expectedIngress.Spec.TLS = []networkingV1.IngressTLS{
		{
			Hosts:      []string{"test.io"},
			SecretName: "kr-test-test.io",
		},
	}

	assert.Equal(t, expectedIngress, foundIngress)
}

func defaultIngress(name, namespace string) *networkingV1.Ingress {
	serviceName := name + "-web"
	blockOwnerDeletion := true
	controller := true
	pathType := networkingV1.PathTypeImplementationSpecific

	return &networkingV1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kubernetes-router-" + name + "-ingress",
			Namespace: namespace,
			Labels: map[string]string{
				appLabel:                     name,
				appBaseServiceNamespaceLabel: namespace,
				appBaseServiceNameLabel:      serviceName,
			},
			// router/api always sent this opt, so the objects in production
			// have it. The kubernetes-router tests called the service below
			// that layer and did not show it.
			Annotations: map[string]string{"tsuru.io/app-teamowner": ""},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "v1",
					Kind:               "Service",
					Name:               name + "-web",
					BlockOwnerDeletion: &blockOwnerDeletion,
					Controller:         &controller,
				},
			},
		},
		Spec: networkingV1.IngressSpec{
			Rules: []networkingV1.IngressRule{
				{
					Host: name + ".mycloud.com",
					IngressRuleValue: networkingV1.IngressRuleValue{
						HTTP: &networkingV1.HTTPIngressRuleValue{
							Paths: []networkingV1.HTTPIngressPath{
								{
									Path:     "",
									PathType: &pathType,
									Backend: networkingV1.IngressBackend{
										Service: &networkingV1.IngressServiceBackend{
											Name: serviceName,
											Port: networkingV1.ServiceBackendPort{
												Number: defaultServicePort,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func TestIngressHasChanges(t *testing.T) {
	existing := &networkingV1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "v1",
					Kind:               "Service",
					Name:               "test-web",
					BlockOwnerDeletion: new(true),
					Controller:         new(true),
				},
			},
		},
	}
	ing := &networkingV1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "networking.k8s.io/v1",
					Kind:               "Ingress",
					Name:               "test-web",
					BlockOwnerDeletion: new(true),
					Controller:         new(true),
				},
			},
		},
	}

	assert.True(t, ingressHasChanges(existing, ing))
}
