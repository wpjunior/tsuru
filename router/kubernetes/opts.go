// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package kubernetes

import (
	"encoding/json"
	"maps"
	"strconv"
	"strings"
)

// Ported from github.com/tsuru/kubernetes-router (router/service.go). The
// parsing rules must stay the same, so the objects this router creates match
// the objects kubernetes-router created.

const (
	Domain       = "domain"
	DomainSuffix = "domain-suffix"
	DomainPrefix = "domain-prefix"
	Route        = "route"
	Acme         = "tls-acme"
	HTTPOnly     = "http-only"
	AcmeCName    = "tls-acme-cname"
	AllPrefixes  = "all-prefixes"

	ExposedPort           = "exposed-port"
	ExternalTrafficPolicy = "external-traffic-policy"

	// optsAnnotation is the name of the annotation used to store opts.
	optsAnnotation = "router.tsuru.io/opts"
)

// Opts has the opts that all the router types use. IngressOpts and
// LoadBalancerOpts embed it and add the opts of their router.
type Opts struct {
	Domain         string
	DomainSuffix   string
	DomainPrefix   string
	AdditionalOpts map[string]string
}

// IngressOpts are the opts of the kubernetes-ingress router.
type IngressOpts struct {
	Opts
	Route             string
	Acme              bool
	HTTPOnly          bool
	AcmeCName         bool
	ExposeAllServices bool
}

// LoadBalancerOpts are the opts of the kubernetes-loadbalancer router.
type LoadBalancerOpts struct {
	Opts
	Pool                  string
	ExposedPort           string
	ExternalTrafficPolicy string
	// HeaderOpts are the default opts of the router, as the X-Router-Opt
	// headers were in kubernetes-router. They are kept for the annotation.
	HeaderOpts []string
}

// ToAnnotations stores the opts as JSON in an annotation. The field names
// and their order are the ones of the kubernetes-router Opts.
func (o *LoadBalancerOpts) ToAnnotations() (map[string]string, error) {
	data, err := json.Marshal(struct {
		Pool                  string            `json:",omitempty"`
		ExposedPort           string            `json:",omitempty"`
		Domain                string            `json:",omitempty"`
		DomainSuffix          string            `json:",omitempty"`
		DomainPrefix          string            `json:",omitempty"`
		ExternalTrafficPolicy string            `json:",omitempty"`
		AdditionalOpts        map[string]string `json:",omitempty"`
		HeaderOpts            []string          `json:",omitempty"`
	}{o.Pool, o.ExposedPort, o.Domain, o.DomainSuffix, o.DomainPrefix, o.ExternalTrafficPolicy, o.AdditionalOpts, o.HeaderOpts})
	if err != nil {
		return nil, err
	}
	return map[string]string{
		optsAnnotation: string(data),
	}, nil
}

func parseIngressOpts(m map[string]any, defaults []string) (o IngressOpts, err error) {
	o.Opts, err = parseOpts(m, defaults, func(k, v string) (bool, error) {
		var err error
		switch k {
		case "tsuru.io/app-pool", ExposedPort, ExternalTrafficPolicy:
			// Opts of the load balancer. kubernetes-router knew them, so they never became annotations.
		case Route:
			o.Route = v
		case HTTPOnly:
			o.HTTPOnly, err = strconv.ParseBool(v)
		case Acme:
			o.Acme, err = strconv.ParseBool(v)
		case AcmeCName:
			o.AcmeCName, err = strconv.ParseBool(v)
		case AllPrefixes:
			o.ExposeAllServices, err = strconv.ParseBool(v)
		default:
			return false, nil
		}
		return true, err
	})
	return o, err
}

func parseLoadBalancerOpts(m map[string]any, defaults []string) (o LoadBalancerOpts, err error) {
	o.HeaderOpts = defaults
	o.Opts, err = parseOpts(m, defaults, func(k, v string) (bool, error) {
		switch k {
		case "tsuru.io/app-pool":
			o.Pool = v
		case ExposedPort:
			o.ExposedPort = v
		case ExternalTrafficPolicy:
			o.ExternalTrafficPolicy = v
		case Route, HTTPOnly, Acme, AcmeCName, AllPrefixes:
			// Opts of the ingress. kubernetes-router knew them, so they never became annotations.
		default:
			return false, nil
		}
		return true, nil
	})
	return o, err
}

// parseOpts parses the app opts. The common string opts fill the fields.
// set gets each other string opt and reports if its router knows the opt.
// The unknown opts go to AdditionalOpts. kubernetes-router decoded the
// same opts from JSON, and a value that is not a string was ignored there too.
// defaults are "key=value" opts that apply when m does not have the key.
func parseOpts(m map[string]any, defaults []string, set func(k, v string) (bool, error)) (o Opts, err error) {
	m = maps.Clone(m)
	if m == nil {
		m = map[string]any{}
	}
	for _, defaultOpt := range defaults {
		parts := strings.SplitN(defaultOpt, "=", 2)
		key := parts[0]
		if _, ok := m[key]; ok {
			continue
		}
		var value string
		if len(parts) > 1 {
			value = parts[1]
		}
		m[key] = value
	}

	o.AdditionalOpts = make(map[string]string)

	for k, v := range m {
		strV, ok := v.(string)
		if !ok {
			continue
		}
		switch k {
		case Domain:
			o.Domain = strV
		case DomainSuffix:
			o.DomainSuffix = strV
		case DomainPrefix:
			o.DomainPrefix = strV
		default:
			known, setErr := set(k, strV)
			if setErr != nil {
				err = setErr
			}
			if !known {
				o.AdditionalOpts[k] = strV
			}
		}
	}

	return o, err
}
