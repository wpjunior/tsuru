// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package kubernetesingress

// Ported from github.com/tsuru/kubernetes-router (kubernetes/ingress.go).

import (
	"context"
	"fmt"
	"maps"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/tsuru/tsuru/log"
	"github.com/tsuru/tsuru/router"
	appTypes "github.com/tsuru/tsuru/types/app"
	v1 "k8s.io/api/core/v1"
	networkingV1 "k8s.io/api/networking/v1"

	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	networkingTypedV1 "k8s.io/client-go/kubernetes/typed/networking/v1"
)

var (
	// AnnotationsACMEKey defines the common annotation used to enable acme-tls
	AnnotationsACMEKey = "kubernetes.io/tls-acme"
	labelCNameIngress  = "router.tsuru.io/is-cname-ingress"
	AnnotationsCNames  = "router.tsuru.io/cnames"
	AnnotationFreeze   = "router.tsuru.io/freeze"

	defaultClassOpt          = "class"
	defaultOptsAsAnnotations = map[string]string{
		defaultClassOpt: "kubernetes.io/ingress.class",
	}
	defaultOptsAsAnnotationsDocs = map[string]string{
		defaultClassOpt: "Ingress class for the Ingress object",
	}

	certManagerIssuerKey        = "cert-manager.io/issuer"
	certManagerClusterIssuerKey = "cert-manager.io/cluster-issuer"
	certManagerIssuerKindKey    = "cert-manager.io/issuer-kind"
	certManagerIssuerGroupKey   = "cert-manager.io/issuer-group"
	certManagerCommonName       = "cert-manager.io/common-name"

	certificatesGVR   = schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}
	issuersGVR        = schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "issuers"}
	clusterIssuersGVR = schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "clusterissuers"}

	certManagerAnnotations = []string{
		certManagerIssuerKey,
		certManagerClusterIssuerKey,
		certManagerIssuerKindKey,
		certManagerIssuerGroupKey,
	}
)

// Cert-manager types
type CertManagerIssuerType int

const (
	certManagerIssuerTypeIssuer = iota
	certManagerIssuerTypeClusterIssuer
	certManagerIssuerTypeExternalIssuer
)

type CertManagerIssuerData struct {
	name       string
	kind       string
	group      string
	issuerType CertManagerIssuerType
}

const (
	errIssuerNotFound         = "issuer %s not found"
	errExternalIssuerNotFound = "external issuer %s not found, err: %s"
	errExternalIssuerInvalid  = "invalid external issuer: %s (requires <resource name>.<resource kind>.<resource group>)"
)

// ingressRouter is the kubernetes-ingress router. It manages the Ingress
// objects of an app in the cluster of the app's pool.
type ingressRouter struct {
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

	DomainSuffix string

	// AnnotationsPrefix defines the common prefix used in the nginx ingress controller
	AnnotationsPrefix string
	// IngressClass defines the default ingress class used by the controller
	IngressClass        string
	UseIngressClassName bool
	HTTPPort            int
	// AddressScheme, when set, prefixes the addresses reported by
	// Addresses (e.g. "https" when TLS is terminated before the ingress
	// controller, such as at a cloud load balancer). Ingresses with a TLS
	// section keep reporting https regardless of this value.
	AddressScheme         string
	OptsAsAnnotations     map[string]string
	OptsAsAnnotationsDocs map[string]string
}

// EnsureBackend creates or updates an Ingress resource to point it to either
// the only service or the one responsible for the process web
func (k *ingressRouter) EnsureBackend(ctx context.Context, app *appTypes.App, o router.EnsureBackendOpts) (err error) {
	defer k.instrument(&err)()
	c, err := k.forApp(ctx, app)
	if err != nil {
		return err
	}
	routerOpts, err := parseOpts(addDefaultOpts(app, o.Opts), k.defaultOpts)
	if err != nil {
		return err
	}
	appName := app.Name
	ns := c.namespace
	ingressClient := c.Client.NetworkingV1().Ingresses(ns)
	isNew := false
	existingIngress, err := k.get(ctx, c, appName)
	if err != nil {
		if !k8sErrors.IsNotFound(err) {
			return err
		}
		isNew = true
	}

	if !isNew && existingIngress != nil {
		if existingIngress.Annotations[AnnotationFreeze] == "true" {
			log.Debugf("Ingress is frozen, skipping: %s/%s", existingIngress.Namespace, existingIngress.Name)
			return nil
		}
	}

	backendTargets, err := getBackendTargets(o.Prefixes, routerOpts.ExposeAllServices)
	if err != nil {
		return err
	}
	backendServices := map[string]*v1.Service{}
	for key, target := range backendTargets {
		backendServices[key], err = c.getWebService(ctx, appName, target)
		if err != nil {
			return err
		}
	}

	domainSuffix := routerOpts.DomainSuffix
	if k.DomainSuffix != "" {
		domainSuffix = k.DomainSuffix
	}

	vhosts := map[string]string{}
	for prefixString := range backendServices {
		prefix := ""
		if prefixString != "default" {
			prefix = prefixString + "."
		}
		if len(routerOpts.Domain) > 0 {
			vhosts[prefixString] = fmt.Sprintf("%s%s", prefix, routerOpts.Domain)
		} else if routerOpts.DomainPrefix == "" {
			vhosts[prefixString] = fmt.Sprintf("%s%s.%s", prefix, appName, domainSuffix)
		} else {
			vhosts[prefixString] = fmt.Sprintf("%s%s.%s.%s", prefix, routerOpts.DomainPrefix, appName, domainSuffix)
		}
	}

	ingress := &networkingV1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:      k.ingressName(appName),
			Namespace: ns,
			Labels: map[string]string{
				appBaseServiceNamespaceLabel: backendTargets["default"]["namespace"],
				appBaseServiceNameLabel:      backendTargets["default"]["service"],
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(backendServices["default"], schema.GroupVersionKind{
					Group:   v1.SchemeGroupVersion.Group,
					Version: v1.SchemeGroupVersion.Version,
					Kind:    "Service",
				}),
			},
		},
		Spec: buildIngressSpec(vhosts, routerOpts.Route, backendServices, k, routerOpts),
	}
	k.fillIngressMeta(ingress, routerOpts, appName, o.Team, o.Tags)
	if routerOpts.Acme {
		k.fillIngressTLS(ingress, appName)
		ingress.ObjectMeta.Annotations[AnnotationsACMEKey] = "true"
	} else {
		k.cleanupCertManagerAnnotations(ingress)
	}
	if len(o.CNames) > 0 {
		ingress.Annotations[AnnotationsCNames] = strings.Join(o.CNames, ",")
	}

	if isNew {
		ingress, err = ingressClient.Create(ctx, ingress, metav1.CreateOptions{})
		if err != nil {
			return err
		}
	} else if ingressHasChanges(existingIngress, ingress) {
		err = k.mergeIngressAndUpdate(ctx, ingress, existingIngress, appName, ingressClient)
		if err != nil {
			return err
		}
	} else {
		ingress = existingIngress
	}

	var existingCNames []string
	if existingIngress != nil {
		existingCNames = strings.Split(existingIngress.Annotations[AnnotationsCNames], ",")
	}
	cnamesToRemove := diffCNames(existingCNames, o.CNames)

	for _, cname := range o.CNames {
		err = k.ensureCNameBackend(ctx, c, ensureCNameBackendOpts{
			appName:    appName,
			parent:     ingress,
			cname:      cname,
			team:       o.Team,
			certIssuer: o.CertIssuers[cname],
			service:    backendServices["default"],
			routerOpts: routerOpts,
			tags:       o.Tags,
		})
		if err != nil {
			err = errors.Wrapf(err, "could not ensure CName: %q", cname)
			return err
		}
	}

	for _, cname := range cnamesToRemove {
		err = k.removeCNameBackend(ctx, c, cname)
		if err != nil {
			err = errors.Wrapf(err, "could not remove CName: %q", cname)
			return err
		}
	}

	return nil
}

func (k *ingressRouter) mergeIngressAndUpdate(ctx context.Context, ingress *networkingV1.Ingress, existingIngress *networkingV1.Ingress, appName string, ingressClient networkingTypedV1.IngressInterface) error {
	ingress.ObjectMeta.ResourceVersion = existingIngress.ObjectMeta.ResourceVersion
	ingress.ObjectMeta.UID = existingIngress.ObjectMeta.UID
	if existingIngress.Spec.DefaultBackend != nil {
		ingress.Spec.DefaultBackend = existingIngress.Spec.DefaultBackend
	}

	if len(existingIngress.Spec.TLS) > 0 && !isManagedByCertManager(existingIngress.Annotations) {
		k.fillIngressTLS(ingress, appName)
	}
	_, err := ingressClient.Update(ctx, ingress, metav1.UpdateOptions{})
	if err != nil {
		return err
	}
	return nil
}

func buildIngressSpec(hosts map[string]string, path string, services map[string]*v1.Service, k *ingressRouter, routerOpts Opts) networkingV1.IngressSpec {
	pathType := networkingV1.PathTypeImplementationSpecific
	rules := []networkingV1.IngressRule{}
	for k, service := range services {
		r := networkingV1.IngressRule{
			Host: hosts[k],
			IngressRuleValue: networkingV1.IngressRuleValue{
				HTTP: &networkingV1.HTTPIngressRuleValue{
					Paths: []networkingV1.HTTPIngressPath{
						{
							Path:     path,
							PathType: &pathType,
							Backend: networkingV1.IngressBackend{
								Service: &networkingV1.IngressServiceBackend{
									Name: service.Name,
									Port: networkingV1.ServiceBackendPort{
										Number: service.Spec.Ports[0].Port,
									},
								},
							},
						},
					},
				},
			},
		}

		rules = append(rules, r)
	}

	if k.UseIngressClassName {
		className := k.IngressClass
		if c := routerOpts.AdditionalOpts[defaultClassOpt]; c != "" {
			className = c
		}
		if className == "" {
			return networkingV1.IngressSpec{Rules: rules}
		}
		return networkingV1.IngressSpec{
			IngressClassName: &className,
			Rules:            rules,
		}
	}

	return networkingV1.IngressSpec{
		Rules: rules,
	}
}

type ensureCNameBackendOpts struct {
	appName    string
	cname      string
	team       string
	certIssuer string
	parent     *networkingV1.Ingress
	service    *v1.Service
	routerOpts Opts
	tags       []string
}

func (k *ingressRouter) ensureCNameBackend(ctx context.Context, c *appCluster, opts ensureCNameBackendOpts) error {
	ingressClient := c.Client.NetworkingV1().Ingresses(c.namespace)
	isNew := false
	existingIngress, err := ingressClient.Get(ctx, k.ingressCName(opts.cname), metav1.GetOptions{})
	if err != nil {
		if !k8sErrors.IsNotFound(err) {
			return err

		}
		isNew = true
	}

	if !isNew && existingIngress != nil {
		if existingIngress.Annotations[AnnotationFreeze] == "true" {
			log.Debugf("Ingress is frozen, skipping: %s/%s", existingIngress.Namespace, existingIngress.Name)
			return nil
		}
	}
	ingress := &networkingV1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:      k.ingressCName(opts.cname),
			Namespace: c.namespace,
			Labels: map[string]string{
				appBaseServiceNamespaceLabel: opts.service.Namespace,
				appBaseServiceNameLabel:      opts.service.Name,
				labelCNameIngress:            "true",
			},

			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(opts.parent, schema.GroupVersionKind{
					Group:   networkingV1.SchemeGroupVersion.Group,
					Version: networkingV1.SchemeGroupVersion.Version,
					Kind:    "Ingress",
				}),
			},
		},
		Spec: buildIngressSpec(map[string]string{"ensureCnameBackend": opts.cname}, opts.routerOpts.Route, map[string]*v1.Service{"ensureCnameBackend": opts.service}, k, opts.routerOpts),
	}

	k.fillIngressMeta(ingress, opts.routerOpts, opts.appName, opts.team, opts.tags)

	if opts.routerOpts.HTTPOnly {
		k.cleanupCertManagerAnnotations(ingress)
	} else if opts.routerOpts.AcmeCName {
		k.fillIngressTLS(ingress, opts.appName)
		ingress.ObjectMeta.Annotations[AnnotationsACMEKey] = "true"
	} else {
		err = k.ensureCNAMECertManagerIssuer(ctx, c, opts, ingress)
		if err != nil {
			return err
		}
	}

	if isNew {
		_, err = ingressClient.Create(ctx, ingress, metav1.CreateOptions{})
		return err
	}

	if ingressHasChanges(existingIngress, ingress) {
		err = k.mergeIngressAndUpdate(ctx, ingress, existingIngress, opts.appName, ingressClient)
		if err != nil {
			return err
		}
	}

	if len(ingress.Spec.TLS) == 0 {
		certificateName := k.secretName(opts.appName, opts.cname)
		return c.ensureCertmanagerCertificateDeleted(ctx, c.namespace, certificateName)
	}

	return nil
}

func (k *clusterClients) ensureCertmanagerCertificateDeleted(ctx context.Context, namespace, certificateName string) error {
	err := k.DynamicClient.Resource(certificatesGVR).Namespace(namespace).Delete(ctx, certificateName, metav1.DeleteOptions{})
	if err != nil && !k8sErrors.IsNotFound(err) {
		return err
	}

	return nil
}

func (k *ingressRouter) ensureCNAMECertManagerIssuer(ctx context.Context, c *appCluster, opts ensureCNameBackendOpts, ingress *networkingV1.Ingress) error {
	if opts.certIssuer == "" {
		// If no cert issuer is provided, we should remove any existing cert issuer annotation
		k.cleanupCertManagerAnnotations(ingress)
	} else {
		// If a cert issuer is provided, we should add it to the ingress
		k.fillIngressTLS(ingress, opts.appName)
		ingress.ObjectMeta.Annotations[certManagerClusterIssuerKey] = opts.certIssuer

		certIssuerData, err := c.getCertManagerIssuerData(ctx, opts.certIssuer, c.namespace)
		if err != nil {
			log.Debugf("Error getting cert manager issuer data: %v", err)
			return err
		}

		log.Debugf("Cert manager issuer data: %v", certIssuerData)

		// Remove previous cermanager annotations if needed and
		// add cert-manager annotations to the ingress.
		k.cleanupCertManagerAnnotations(ingress)

		ingress.Annotations[certManagerCommonName] = opts.cname

		switch certIssuerData.issuerType {

		case certManagerIssuerTypeIssuer:
			ingress.ObjectMeta.Annotations[certManagerIssuerKey] = certIssuerData.name

		case certManagerIssuerTypeClusterIssuer:
			ingress.ObjectMeta.Annotations[certManagerClusterIssuerKey] = certIssuerData.name

		case certManagerIssuerTypeExternalIssuer:
			ingress.ObjectMeta.Annotations[certManagerIssuerKey] = certIssuerData.name
			ingress.ObjectMeta.Annotations[certManagerIssuerKindKey] = certIssuerData.kind
			ingress.ObjectMeta.Annotations[certManagerIssuerGroupKey] = certIssuerData.group
		}
	}

	return nil
}

func (k *ingressRouter) cleanupCertManagerAnnotations(ingress *networkingV1.Ingress) {
	for _, annotation := range certManagerAnnotations {
		delete(ingress.Annotations, annotation)
	}
}

func (k *ingressRouter) removeCNameBackend(ctx context.Context, c *appCluster, cname string) error {
	err := c.Client.NetworkingV1().Ingresses(c.namespace).Delete(ctx, k.ingressCName(cname), metav1.DeleteOptions{})
	if err != nil && !k8sErrors.IsNotFound(err) {
		return err
	}
	return nil
}

// RemoveBackend removes the Ingress resource associated with the app
func (k *ingressRouter) RemoveBackend(ctx context.Context, app *appTypes.App) (err error) {
	defer k.instrument(&err)()
	c, err := k.forApp(ctx, app)
	if err != nil {
		return err
	}
	ns := c.namespace
	client := c.Client.NetworkingV1().Ingresses(ns)
	deletePropagation := metav1.DeletePropagationForeground
	err = client.Delete(ctx, k.ingressName(app.Name), metav1.DeleteOptions{PropagationPolicy: &deletePropagation})
	if k8sErrors.IsNotFound(err) {
		return nil
	}
	return err
}

// Addresses gets the address of the loadbalancer associated with
// the app Ingress resource
func (k *ingressRouter) Addresses(ctx context.Context, app *appTypes.App) (_ []string, err error) {
	defer k.instrument(&err)()
	// A missing app custom resource fails forApp, and it means no Ingress yet,
	// as it did in kubernetes-router.
	c, err := k.forApp(ctx, app)
	var ingress *networkingV1.Ingress
	if err == nil {
		ingress, err = k.get(ctx, c, app.Name)
	}
	if err != nil {
		if k8sErrors.IsNotFound(err) {
			return []string{""}, nil
		}
		return nil, err
	}
	hosts := []string{}
	urls := []string{}
	for _, rule := range ingress.Spec.Rules {
		host := rule.Host
		if k.HTTPPort != 0 {
			host = net.JoinHostPort(rule.Host, strconv.Itoa(k.HTTPPort))
		}
		if k.AddressScheme != "" {
			host = fmt.Sprintf("%s://%s", k.AddressScheme, host)
		}
		hosts = append(hosts, host)
	}
	for _, hostTLS := range ingress.Spec.TLS {
		for _, h := range hostTLS.Hosts {
			urls = append(urls, fmt.Sprintf("https://%v", h))
		}
	}
	if len(urls) > 0 {
		return urls, nil
	}
	return hosts, nil
}
func (k *ingressRouter) GetBackendStatus(ctx context.Context, app *appTypes.App) (_ router.RouterBackendStatus, err error) {
	defer k.instrument(&err)()
	// A missing app custom resource fails forApp, and it means no Ingress yet,
	// as it did in kubernetes-router.
	c, err := k.forApp(ctx, app)
	var ingress *networkingV1.Ingress
	if err == nil {
		ingress, err = k.get(ctx, c, app.Name)
	}
	if err != nil {
		if k8sErrors.IsNotFound(err) {
			return router.RouterBackendStatus{Status: router.BackendStatusNotReady, Detail: "waiting for deploy"}, nil
		}
		return router.RouterBackendStatus{Status: router.BackendStatusNotReady}, err
	}
	if isIngressReady(ingress) {
		return router.RouterBackendStatus{Status: router.BackendStatusReady}, nil
	}
	detail, err := c.getStatusForRuntimeObject(ctx, ingress.Namespace, "Ingress", ingress.UID)
	if err != nil {
		return router.RouterBackendStatus{Status: router.BackendStatusNotReady}, err
	}

	return router.RouterBackendStatus{Status: router.BackendStatusNotReady, Detail: detail}, nil
}

func (k *ingressRouter) get(ctx context.Context, c *appCluster, appName string) (*networkingV1.Ingress, error) {
	ns := c.namespace
	client := c.Client.NetworkingV1().Ingresses(ns)
	ingress, err := client.Get(ctx, k.ingressName(appName), metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return ingress, nil
}

func (s *ingressRouter) ingressName(appName string) string {
	return s.hashedResourceName("kubernetes-router-" + appName + "-ingress")
}

func (s *ingressRouter) ingressCName(cname string) string {
	return s.hashedResourceName("kubernetes-router-cname-" + cname)
}

func (s *ingressRouter) secretName(appName, certName string) string {
	return s.hashedResourceName("kr-" + appName + "-" + certName)
}

func (s *ingressRouter) annotationWithPrefix(suffix string) string {
	if s.AnnotationsPrefix == "" {
		return suffix
	}
	return fmt.Sprintf("%v/%v", s.AnnotationsPrefix, suffix)
}

// AddCertificate adds certificates to app ingress
func (k *ingressRouter) AddCertificate(ctx context.Context, app *appTypes.App, certCname, certificate, key string) (err error) {
	defer k.instrument(&err)()
	c, err := k.forApp(ctx, app)
	if err != nil {
		return err
	}
	appName := app.Name
	ns := c.namespace
	ingressClient := c.Client.NetworkingV1().Ingresses(ns)
	secret := c.Client.CoreV1().Secrets(ns)
	ingress, err := k.targetIngressForCertificate(ctx, c, appName, certCname)
	if err != nil {
		return err
	}

	if isManagedByCertManager(ingress.Annotations) {
		return fmt.Errorf("cannot add certificate to ingress %s, it is managed by cert-manager", ingress.Name)
	}

	foundCname := false
	foundCNames := []string{}
	for _, rules := range ingress.Spec.Rules {
		foundCNames = append(foundCNames, rules.Host)

		if rules.Host == certCname {
			foundCname = true
			break
		}
	}

	if !foundCname {
		return fmt.Errorf("cname %s is not found in ingress %s, found cnames: %s", certCname, ingress.Name, strings.Join(foundCNames, ", "))
	}

	if ingress.Annotations[AnnotationsACMEKey] == "true" {
		return fmt.Errorf("cannot add certificate to ingress %s, it is managed by ACME", ingress.Name)
	}

	secretName := k.secretName(appName, certCname)
	tlsSecret := v1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: ns,
			Labels: map[string]string{
				appLabel:    appName,
				domainLabel: certCname,
			},
			Annotations: make(map[string]string),
		},
		Type: "kubernetes.io/tls",
		StringData: map[string]string{
			"tls.key": key,
			"tls.crt": certificate,
		},
	}
	_, err = secret.Create(ctx, &tlsSecret, metav1.CreateOptions{})

	if k8sErrors.IsAlreadyExists(err) {
		var existingSecret *v1.Secret
		existingSecret, err = secret.Get(ctx, secretName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		tlsSecret.ResourceVersion = existingSecret.ResourceVersion
		_, err = secret.Update(ctx, &tlsSecret, metav1.UpdateOptions{})
	}

	if err != nil {
		return err
	}

	tlsSpecExists := false
	for index, ingressTLS := range ingress.Spec.TLS {
		if ingressTLS.SecretName == tlsSecret.Name {
			ingress.Spec.TLS[index].Hosts = []string{certCname}
			tlsSpecExists = true
			break
		}
	}

	if !tlsSpecExists {
		ingress.Spec.TLS = append(ingress.Spec.TLS,
			[]networkingV1.IngressTLS{
				{
					Hosts:      []string{certCname},
					SecretName: tlsSecret.Name,
				},
			}...)
	}
	_, err = ingressClient.Update(ctx, ingress, metav1.UpdateOptions{})
	return err
}

func (k *ingressRouter) targetIngressForCertificate(ctx context.Context, c *appCluster, appName string, certCname string) (*networkingV1.Ingress, error) {
	ns := c.namespace
	ingressClient := c.Client.NetworkingV1().Ingresses(ns)
	ingressCName, err := ingressClient.Get(ctx, k.ingressCName(certCname), metav1.GetOptions{})
	if err != nil {
		if !k8sErrors.IsNotFound(err) {
			return nil, err
		}
	}
	if ingressCName != nil && ingressCName.Labels[appLabel] == appName {
		return ingressCName, nil
	}
	return k.get(ctx, c, appName)
}

// GetCertificate get certificates from app ingress
func (k *ingressRouter) GetCertificate(ctx context.Context, app *appTypes.App, certCname string) (_ string, err error) {
	defer k.instrument(&err)()
	c, err := k.forApp(ctx, app)
	if err != nil {
		return "", err
	}
	appName := app.Name
	ns := c.namespace
	secret := c.Client.CoreV1().Secrets(ns)

	secretName := k.secretName(appName, certCname)
	retSecret, err := secret.Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		if k8sErrors.IsNotFound(err) {
			log.Debugf("Secret %s/%s is not found\n", ns, secretName)
			return "", router.ErrCertificateNotFound
		}
		return "", err
	}

	return string(retSecret.Data["tls.crt"]), nil
}

// RemoveCertificate delete certificates from app ingress
func (k *ingressRouter) RemoveCertificate(ctx context.Context, app *appTypes.App, certCname string) (err error) {
	defer k.instrument(&err)()
	c, err := k.forApp(ctx, app)
	if err != nil {
		return err
	}
	appName := app.Name
	ns := c.namespace
	ingressClient := c.Client.NetworkingV1().Ingresses(ns)
	ingress, err := k.targetIngressForCertificate(ctx, c, appName, certCname)
	if err != nil {
		return err
	}
	if ingress.Annotations[AnnotationsACMEKey] == "true" {
		return fmt.Errorf("cannot remove certificate from ingress %s, it is managed by ACME", ingress.Name)
	}

	if isManagedByCertManager(ingress.Annotations) {
		return fmt.Errorf("cannot remove certificate to ingress %s, it is managed by cert-manager", ingress.Name)
	}

	secret := c.Client.CoreV1().Secrets(ns)
	ingress.Spec.TLS = slices.DeleteFunc(ingress.Spec.TLS, func(tls networkingV1.IngressTLS) bool {
		return slices.Contains(tls.Hosts, certCname)
	})
	_, err = ingressClient.Update(ctx, ingress, metav1.UpdateOptions{})
	if err != nil {
		return err
	}
	err = secret.Delete(ctx, k.secretName(appName, certCname), metav1.DeleteOptions{})
	return err
}

// GetInfo returns the supported options and their docs.
func (s *ingressRouter) GetInfo(ctx context.Context) (map[string]string, error) {
	opts := map[string]string{
		Domain:      "Domain used on Ingress.",
		Acme:        "If set to true, adds ingress TLS options to Ingress. Defaults to false.",
		Route:       "Path used on Ingress rule.",
		AllPrefixes: "If set to true, exposes all of the services of the app, allowing them to be accessible from the router.",
	}
	docs := mergeMaps(defaultOptsAsAnnotationsDocs, s.OptsAsAnnotationsDocs)
	for k, v := range mergeMaps(defaultOptsAsAnnotations, s.OptsAsAnnotations) {
		opts[k] = v
		if docs[k] != "" {
			opts[k] = docs[k]
		}
	}
	return opts, nil
}

func (s *ingressRouter) fillIngressMeta(i *networkingV1.Ingress, routerOpts Opts, appName string, team string, tags []string) {
	if i.ObjectMeta.Labels == nil {
		i.ObjectMeta.Labels = map[string]string{}
	}
	if i.ObjectMeta.Annotations == nil {
		i.ObjectMeta.Annotations = map[string]string{}
	}
	maps.Copy(i.ObjectMeta.Labels, s.Labels)
	maps.Copy(i.ObjectMeta.Annotations, s.Annotations)
	i.ObjectMeta.Labels[appLabel] = appName
	i.ObjectMeta.Labels[teamLabel] = team

	additionalOpts := routerOpts.AdditionalOpts
	if s.IngressClass != "" && !s.UseIngressClassName {
		additionalOpts = mergeMaps(map[string]string{
			defaultClassOpt: s.IngressClass,
		}, routerOpts.AdditionalOpts)
	}

	optsAsAnnotations := mergeMaps(defaultOptsAsAnnotations, s.OptsAsAnnotations)
	for optName, optValue := range additionalOpts {
		if optName == defaultClassOpt && s.UseIngressClassName {
			// the class is set on spec.ingressClassName, see buildIngressSpec
			continue
		}
		labelName, ok := optsAsAnnotations[optName]
		if !ok {
			if strings.Contains(optName, "/") {
				labelName = optName
			} else {
				labelName = s.annotationWithPrefix(optName)
			}
		}
		if name, ok := strings.CutSuffix(labelName, "-"); ok {
			delete(i.ObjectMeta.Annotations, name)
		} else {
			i.ObjectMeta.Annotations[labelName] = optValue
		}
	}

	for _, tag := range tags {
		parts := strings.SplitN(tag, "=", 2)
		var key, value string
		if len(parts) != 2 {
			continue
		}

		key = parts[0]
		value = parts[1]

		if key == "" {
			continue
		}
		labelName := customTagPrefixLabel + key
		if len(validation.IsQualifiedName(labelName)) > 0 {
			// Ignoring tags that are not valid identifiers for labels or annotations
			continue
		}
		i.ObjectMeta.Labels[labelName] = value
	}
}

func (s *clusterClients) validateCustomIssuer(ctx context.Context, resource CertManagerIssuerData, ns string) error {
	mapping, err := s.RESTMapper.RESTMapping(schema.GroupKind{Group: resource.group, Kind: resource.kind})
	if err != nil {
		return err
	}

	resourceClient := s.DynamicClient.Resource(mapping.Resource)
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		_, err = resourceClient.Namespace(ns).Get(ctx, resource.name, metav1.GetOptions{})
	} else {
		_, err = resourceClient.Get(ctx, resource.name, metav1.GetOptions{})
	}
	return err
}

func (s *clusterClients) getCertManagerIssuerData(ctx context.Context, issuerName, namespace string) (CertManagerIssuerData, error) {
	if strings.Contains(issuerName, ".") {
		// Treat as external issuer since it's more general
		parts := strings.SplitN(issuerName, ".", 3)
		if len(parts) != 3 {
			return CertManagerIssuerData{}, fmt.Errorf(errExternalIssuerInvalid, issuerName)
		}
		cmIssuerData := CertManagerIssuerData{
			name:       parts[0],
			kind:       parts[1],
			group:      parts[2],
			issuerType: certManagerIssuerTypeExternalIssuer,
		}

		if err := s.validateCustomIssuer(ctx, cmIssuerData, namespace); err != nil {
			return CertManagerIssuerData{}, fmt.Errorf(errExternalIssuerNotFound, issuerName, err.Error())
		}

		return cmIssuerData, nil
	}

	// Treat as CertManager issuer
	_, err := s.DynamicClient.Resource(issuersGVR).Namespace(namespace).Get(ctx, issuerName, metav1.GetOptions{})
	if err != nil && !k8sErrors.IsNotFound(err) {
		return CertManagerIssuerData{}, err
	}

	if err == nil {
		return CertManagerIssuerData{
			name:       issuerName,
			issuerType: certManagerIssuerTypeIssuer,
		}, nil
	}

	// Check if it's a cluster issuer
	_, err = s.DynamicClient.Resource(clusterIssuersGVR).Get(ctx, issuerName, metav1.GetOptions{})
	if err != nil && !k8sErrors.IsNotFound(err) {
		return CertManagerIssuerData{}, err
	}

	if err == nil {
		return CertManagerIssuerData{
			name:       issuerName,
			issuerType: certManagerIssuerTypeClusterIssuer,
		}, nil
	}

	// Issuer not found
	return CertManagerIssuerData{}, fmt.Errorf(errIssuerNotFound, issuerName)
}

func (s *ingressRouter) fillIngressTLS(i *networkingV1.Ingress, appName string) {
	tlsRules := []networkingV1.IngressTLS{}
	if len(i.Spec.Rules) > 0 {
		for _, rule := range i.Spec.Rules {
			tlsRules = append(tlsRules, networkingV1.IngressTLS{
				Hosts:      []string{rule.Host},
				SecretName: s.secretName(appName, rule.Host),
			})
		}
	}
	i.Spec.TLS = tlsRules
}

func ingressHasChanges(existing *networkingV1.Ingress, ing *networkingV1.Ingress) (hasChanges bool) {
	if !reflect.DeepEqual(existing.Spec, ing.Spec) {
		return true
	}

	if !reflect.DeepEqual(existing.OwnerReferences, ing.OwnerReferences) {
		return true
	}

	if existing.Annotations[AnnotationsCNames] != ing.Annotations[AnnotationsCNames] {
		return true
	}

	for key, value := range ing.Annotations {
		if existing.Annotations[key] != value {
			return true
		}
	}
	for key, value := range ing.Labels {
		if existing.Labels[key] != value {
			return true
		}
	}
	return false
}

func isIngressReady(ingress *networkingV1.Ingress) bool {
	if len(ingress.Status.LoadBalancer.Ingress) == 0 {
		return false
	}
	return ingress.Status.LoadBalancer.Ingress[0].IP != "" || ingress.Status.LoadBalancer.Ingress[0].Hostname != ""
}

func isManagedByCertManager(annotations map[string]string) bool {
	for _, annotation := range certManagerAnnotations {
		if _, ok := annotations[annotation]; ok {
			return true
		}
	}
	return false
}
