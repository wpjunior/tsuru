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

// Opts used when creating/updating routers. The field order and the JSON
// tags are the ones of kubernetes-router, because ToAnnotations stores the
// JSON in an annotation.
type Opts struct {
	Pool                  string            `json:",omitempty"`
	ExposedPort           string            `json:",omitempty"`
	Domain                string            `json:",omitempty"`
	Route                 string            `json:",omitempty"`
	DomainSuffix          string            `json:",omitempty"`
	DomainPrefix          string            `json:",omitempty"`
	ExternalTrafficPolicy string            `json:",omitempty"`
	AdditionalOpts        map[string]string `json:",omitempty"`
	HeaderOpts            []string          `json:",omitempty"`
	Acme                  bool              `json:",omitempty"`
	HTTPOnly              bool              `json:",omitempty"`
	AcmeCName             bool              `json:",omitempty"`
	ExposeAllServices     bool              `json:",omitempty"`
}

func (o *Opts) ToAnnotations() (map[string]string, error) {
	data, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		optsAnnotation: string(data),
	}, nil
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

	o.HeaderOpts = defaults
	o.AdditionalOpts = make(map[string]string)

	for k, v := range m {
		strV, ok := v.(string)
		if !ok {
			continue
		}
		switch k {
		case "tsuru.io/app-pool":
			o.Pool = strV
		case ExposedPort:
			o.ExposedPort = strV
		case ExternalTrafficPolicy:
			o.ExternalTrafficPolicy = strV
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
		case Acme:
			o.Acme, err = strconv.ParseBool(strV)
		case AcmeCName:
			o.AcmeCName, err = strconv.ParseBool(strV)
		case AllPrefixes:
			o.ExposeAllServices, err = strconv.ParseBool(strV)
		default:
			o.AdditionalOpts[k] = strV
		}
	}

	return o, err
}
