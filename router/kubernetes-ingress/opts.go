// Copyright 2026 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package kubernetesingress

import (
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
)

// Opts used when creating/updating routers
type Opts struct {
	Domain            string
	Route             string
	DomainSuffix      string
	DomainPrefix      string
	AdditionalOpts    map[string]string
	Acme              bool
	HTTPOnly          bool
	AcmeCName         bool
	ExposeAllServices bool
}

// parseOpts parses the app opts. Known string opts fill the fields, and the
// other string opts go to AdditionalOpts. kubernetes-router decoded the
// same opts from JSON, and a value that is not a string was ignored there too.
// defaults are "key=value" opts that apply when m does not have the key.
func parseOpts(m map[string]any, defaults []string) (o Opts, err error) {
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
		case "tsuru.io/app-pool", "exposed-port", "external-traffic-policy":
			// kubernetes-router knew these opts, so they never became annotations.
		case Domain:
			o.Domain = strV
		case DomainSuffix:
			o.DomainSuffix = strV
		case DomainPrefix:
			o.DomainPrefix = strV
		case Route:
			o.Route = strV
		case HTTPOnly:
			o.HTTPOnly, err = strconv.ParseBool(strV)
			if err != nil {
				o.HTTPOnly = false
			}
		case Acme:
			o.Acme, err = strconv.ParseBool(strV)
			if err != nil {
				o.Acme = false
			}
		case AcmeCName:
			o.AcmeCName, err = strconv.ParseBool(strV)
			if err != nil {
				o.AcmeCName = false
			}
		case AllPrefixes:
			o.ExposeAllServices, err = strconv.ParseBool(strV)
			if err != nil {
				o.ExposeAllServices = false
			}
		default:
			o.AdditionalOpts[k] = strV
		}
	}

	return o, err
}
