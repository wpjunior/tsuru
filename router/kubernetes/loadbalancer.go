// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package kubernetes

// Ported from github.com/tsuru/kubernetes-router (kubernetes/loadbalancer.go).

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/tsuru/tsuru/router"
	appTypes "github.com/tsuru/tsuru/types/app"
	v1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	// defaultLBPort is the default exposed port to the LB
	defaultLBPort = 80

	// exposeAllPortsOpt is the flag used to expose all ports in the LB
	exposeAllPortsOpt = "expose-all-ports"

	annotationOptPrefix = "svc-annotation-"
)

var _ router.Router = &loadBalancerRouter{}

// loadBalancerRouter is the kubernetes-loadbalancer router. It manages the LoadBalancer
// service of an app in the cluster of the app's pool.
type loadBalancerRouter struct {
	baseRouter

	// OptsAsLabels maps router additional options to labels to be set on the service
	OptsAsLabels map[string]string

	// OptsAsLabelsDocs maps router additional options to user friendly help text
	OptsAsLabelsDocs map[string]string

	// PoolLabels maps router additional options for a given pool to be set on the service
	PoolLabels map[string]map[string]string
}

func (s *loadBalancerRouter) GetType() string { return loadBalancerRouterType }

// RemoveBackend removes the LoadBalancer service
func (s *loadBalancerRouter) RemoveBackend(ctx context.Context, app *appTypes.App) (err error) {
	defer s.instrument(&err)()
	// A missing app custom resource fails forApp, and it means no service, as
	// it did in kubernetes-router.
	c, err := s.forApp(ctx, app)
	if err == nil {
		err = c.Client.CoreV1().Services(c.namespace).Delete(ctx, s.serviceName(app.Name), metav1.DeleteOptions{})
	}
	if k8sErrors.IsNotFound(err) {
		return nil
	}
	return err
}

// Addresses returns the LoadBalancer IP
func (s *loadBalancerRouter) Addresses(ctx context.Context, app *appTypes.App) (_ []string, err error) {
	defer s.instrument(&err)()
	service, _, err := s.getLBServiceForApp(ctx, app)
	if err != nil {
		if k8sErrors.IsNotFound(err) {
			return []string{""}, nil
		}
		return nil, err
	}
	var addr string
	lbs := service.Status.LoadBalancer.Ingress
	if service.Annotations[externalDNSHostnameLabel] != "" {
		hostnames := strings.Split(service.Annotations[externalDNSHostnameLabel], ",")
		return hostnames, nil
	}
	if len(lbs) != 0 {
		addr = lbs[0].IP
		ports := service.Spec.Ports
		if len(ports) != 0 {
			addr = fmt.Sprintf("%s:%d", addr, ports[0].Port)
		}
		if lbs[0].Hostname != "" {
			addr = lbs[0].Hostname
		}
	}
	return []string{addr}, nil
}

// supportedOptions returns all the supported options
func (s *loadBalancerRouter) supportedOptions() map[string]string {
	opts := map[string]string{
		ExposedPort:       "",
		exposeAllPortsOpt: "Expose all ports used by application in the Load Balancer. Defaults to false.",
	}
	for k, v := range s.OptsAsLabels {
		opts[k] = v
		if s.OptsAsLabelsDocs[k] != "" {
			opts[k] = s.OptsAsLabelsDocs[k]
		}
	}
	return opts
}

// GetInfo returns the supported options and their docs.
func (s *loadBalancerRouter) GetInfo(ctx context.Context) (map[string]string, error) {
	opts := s.supportedOptions()
	// The kubernetes-router API filled the doc of an option with an empty doc.
	if opts[ExposedPort] == "" {
		opts[ExposedPort] = "Port to be exposed by the Load Balancer. Defaults to 80."
	}
	return opts, nil
}

func (s *loadBalancerRouter) GetBackendStatus(ctx context.Context, app *appTypes.App) (_ router.RouterBackendStatus, err error) {
	defer s.instrument(&err)()
	service, c, err := s.getLBServiceForApp(ctx, app)
	if err != nil {
		if k8sErrors.IsNotFound(err) {
			return router.RouterBackendStatus{Status: router.BackendStatusNotReady, Detail: "waiting for deploy"}, nil
		}
		return router.RouterBackendStatus{Status: router.BackendStatusNotReady}, err
	}
	if isReady(service) {
		return router.RouterBackendStatus{Status: router.BackendStatusReady}, nil
	}
	detail, err := c.getStatusForRuntimeObject(ctx, service.Namespace, "Service", service.UID)
	if err != nil {
		return router.RouterBackendStatus{Status: router.BackendStatusNotReady}, err
	}

	return router.RouterBackendStatus{Status: router.BackendStatusNotReady, Detail: detail}, nil
}

// getLBServiceForApp finds the cluster of the app and gets the service. A
// missing app custom resource fails forApp with a not found error, and it
// means no service yet, as it did in kubernetes-router.
func (s *loadBalancerRouter) getLBServiceForApp(ctx context.Context, app *appTypes.App) (*v1.Service, *appCluster, error) {
	c, err := s.forApp(ctx, app)
	if err != nil {
		return nil, nil, err
	}
	service, err := s.getLBService(ctx, c, app.Name)
	return service, c, err
}

func (s *loadBalancerRouter) getLBService(ctx context.Context, c *appCluster, appName string) (*v1.Service, error) {
	return c.Client.CoreV1().Services(c.namespace).Get(ctx, s.serviceName(appName), metav1.GetOptions{})
}

func (s *loadBalancerRouter) serviceName(appName string) string {
	return hashedResourceName(s.instance, fmt.Sprintf("%s-router-lb", appName), 63)
}

func isReady(service *v1.Service) bool {
	if len(service.Status.LoadBalancer.Ingress) == 0 {
		return false
	}
	// NOTE: aws load-balancers does not have IP
	return service.Status.LoadBalancer.Ingress[0].IP != "" || service.Status.LoadBalancer.Ingress[0].Hostname != ""
}

// EnsureBackend creates or updates the LoadBalancer service copying the web
// service labels, selectors, annotations and ports
func (s *loadBalancerRouter) EnsureBackend(ctx context.Context, app *appTypes.App, o router.EnsureBackendOpts) (err error) {
	defer s.instrument(&err)()
	c, err := s.forApp(ctx, app)
	if err != nil {
		return err
	}
	opts, err := parseLoadBalancerOpts(addDefaultOpts(app, o.Opts), s.defaultOpts)
	if err != nil {
		return err
	}
	return s.ensure(ctx, c, app.Name, opts, o.Team, o.Prefixes)
}

func (s *loadBalancerRouter) ensure(ctx context.Context, c *appCluster, appName string, opts LoadBalancerOpts, team string, prefixes []router.BackendPrefix) error {
	isNew := false
	existingLBService, err := s.getLBService(ctx, c, appName)
	var lbService *v1.Service
	if err != nil {
		if !k8sErrors.IsNotFound(err) {
			return err
		}
		isNew = true
		lbService = &v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      s.serviceName(appName),
				Namespace: c.namespace,
			},
			Spec: v1.ServiceSpec{
				Type: v1.ServiceTypeLoadBalancer,
			},
		}
	}
	if !isNew {
		lbService = existingLBService.DeepCopy()
	}
	if isFrozenSvc(lbService) {
		return nil
	}

	if opts.ExternalTrafficPolicy == "Cluster" || opts.ExternalTrafficPolicy == "Local" {
		lbService.Spec.ExternalTrafficPolicy = v1.ServiceExternalTrafficPolicyType(opts.ExternalTrafficPolicy)
	}

	defaultTarget, err := getDefaultBackendTarget(prefixes)
	if err != nil {
		return err
	}

	webService, err := c.getWebService(ctx, appName, defaultTarget)
	if err != nil {
		return err
	}

	lbService.Spec.Selector = webService.Spec.Selector

	err = s.fillLabelsAndAnnotations(lbService, appName, webService, opts, defaultTarget, team)
	if err != nil {
		return err
	}

	lbService.Spec.Ports = portsForService(lbService, opts, webService)

	if isNew {
		_, err = c.Client.CoreV1().Services(lbService.Namespace).Create(ctx, lbService, metav1.CreateOptions{})
		return err
	}

	if serviceHasChanges(existingLBService, lbService) {
		_, err = c.Client.CoreV1().Services(lbService.Namespace).Update(ctx, lbService, metav1.UpdateOptions{})
		return err
	}

	return nil
}

func (s *loadBalancerRouter) fillLabelsAndAnnotations(svc *v1.Service, appName string, webService *v1.Service, opts LoadBalancerOpts, backendTarget map[string]string, team string) error {
	optsLabels := make(map[string]string)
	registeredOpts := s.supportedOptions()

	optsAnnotations, err := opts.ToAnnotations()
	if err != nil {
		return err
	}
	annotations := mergeMaps(s.Annotations, optsAnnotations)

	for optName, optValue := range opts.AdditionalOpts {
		if labelName, ok := s.OptsAsLabels[optName]; ok {
			optsLabels[labelName] = optValue
			continue
		}
		if _, ok := registeredOpts[optName]; ok {
			continue
		}

		if strings.HasPrefix(optName, annotationOptPrefix) {
			// Legacy tsuru versions do not support opt names with `.`. As a
			// workaround we accept opts with the prefix `svc-annotation-` to
			// use `:` instead of `.`.
			optName = strings.TrimPrefix(optName, annotationOptPrefix)
			optName = strings.ReplaceAll(optName, ":", ".")
		}

		if strings.HasSuffix(optName, "-") {
			delete(annotations, strings.TrimSuffix(optName, "-"))
		} else if optValue == "" {
			delete(annotations, optName)
		} else {
			annotations[optName] = optValue
		}
	}

	vhost := ""
	if len(opts.Domain) > 0 {
		vhost = opts.Domain
	} else if opts.DomainSuffix != "" {
		if opts.DomainPrefix == "" {
			vhost = fmt.Sprintf("%v.%v", appName, opts.DomainSuffix)
		} else {
			vhost = fmt.Sprintf("%v.%v.%v", opts.DomainPrefix, appName, opts.DomainSuffix)
		}
	}
	if vhost != "" {
		annotations[externalDNSHostnameLabel] = vhost
	}

	standardLabels := map[string]string{
		appLabel:             appName,
		managedServiceLabel:  "true",
		externalServiceLabel: "true",
		appPoolLabel:         opts.Pool,
	}
	if team != "" {
		standardLabels[teamLabel] = team
	}

	labels := []map[string]string{
		svc.Labels,
		s.PoolLabels[opts.Pool],
		optsLabels,
		s.Labels,
		standardLabels,
	}

	if webService != nil {
		labels = append(labels, webService.Labels)
		annotations = mergeMaps(annotations, webService.Annotations)
	}

	labels = append(labels, map[string]string{
		appBaseServiceNamespaceLabel: backendTarget["namespace"],
		appBaseServiceNameLabel:      backendTarget["service"],
	})

	svc.Labels = mergeMaps(labels...)
	svc.Annotations = annotations
	return nil
}

func portsForService(svc *v1.Service, opts LoadBalancerOpts, baseSvc *v1.Service) []v1.ServicePort {
	additionalPort, _ := strconv.Atoi(opts.ExposedPort)
	if additionalPort == 0 {
		additionalPort = defaultLBPort
	}

	existingPorts := map[int32]*v1.ServicePort{}
	for i, port := range svc.Spec.Ports {
		existingPorts[port.Port] = &svc.Spec.Ports[i]
	}

	exposeAllPorts, _ := strconv.ParseBool(opts.AdditionalOpts[exposeAllPortsOpt])

	var basePorts, wantedPorts []v1.ServicePort
	if baseSvc != nil {
		basePorts = baseSvc.Spec.Ports
	}

	for _, basePort := range basePorts {
		if len(wantedPorts) == 0 {
			var name string
			if basePort.Name != "" {
				name = fmt.Sprintf("%s-extra", basePort.Name)
			} else {
				name = fmt.Sprintf("port-%d", additionalPort)
			}
			wantedPorts = append(wantedPorts, v1.ServicePort{
				Name:       name,
				Protocol:   basePort.Protocol,
				Port:       int32(additionalPort),
				TargetPort: basePort.TargetPort,
			})
		}
		if !exposeAllPorts {
			break
		}

		if basePort.Port == int32(additionalPort) {
			// Skipping ports conflicting with additional port
			continue
		}
		basePort.NodePort = 0
		wantedPorts = append(wantedPorts, basePort)
	}

	if len(wantedPorts) == 0 {
		wantedPorts = append(wantedPorts, v1.ServicePort{
			Name:       fmt.Sprintf("port-%d", additionalPort),
			Protocol:   v1.ProtocolTCP,
			Port:       int32(additionalPort),
			TargetPort: intstr.FromInt(defaultServicePort),
		})
	}

	for i := range wantedPorts {
		existingPort, ok := existingPorts[wantedPorts[i].Port]
		if ok {
			wantedPorts[i].NodePort = existingPort.NodePort
		}
	}

	return wantedPorts
}

func serviceHasChanges(existing *v1.Service, svc *v1.Service) bool {
	if !reflect.DeepEqual(existing.Spec, svc.Spec) {
		return true
	}
	for key, value := range svc.Annotations {
		if existing.Annotations[key] != value {
			return true
		}
	}
	for key, value := range svc.Labels {
		if existing.Labels[key] != value {
			return true
		}
	}
	return false
}

func isFrozenSvc(svc *v1.Service) bool {
	if svc == nil || svc.Labels == nil {
		return false
	}
	frozen, _ := strconv.ParseBool(svc.Labels[routerFreezeLabel])
	return frozen
}
