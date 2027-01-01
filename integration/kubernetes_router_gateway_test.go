// Copyright 2027 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package integration

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path"
	"slices"
	"time"

	check "gopkg.in/check.v1"
)

// gatewayRouterConfig points an api router to the gateway-api mode of the
// kubernetes-router of the tsuru-stack chart, with the credentials of the
// chart. kubernetes-router ignores its -gateway-namespace flag, so the
// namespace of the Gateway goes in a header. The router is http-only,
// because the Gateway of scripts/localkube-integration.sh has only an HTTP
// listener.
const gatewayRouterConfig = `'{"api-url": "http://tsuru-kubernetes-router/api/gateway-api", "headers": {"Authorization": "Basic YWRtaW46bXlwYXNzd29yZA==", "X-Gateway-Name": "contour", "X-Gateway-Namespace": "projectcontour", "X-Router-Opt": "http-only=true"}}'`

// httpRoute has the fields of a Gateway API HTTPRoute that the test reads.
type httpRoute struct {
	Metadata struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		ParentRefs []struct {
			Name        string  `json:"name"`
			Namespace   string  `json:"namespace"`
			SectionName *string `json:"sectionName"`
		} `json:"parentRefs"`
		Hostnames []string `json:"hostnames"`
	} `json:"spec"`
}

// kubernetesRouterGateway tests the gateway-api mode of kubernetes-router
// through an api router: the HTTPRoute of an app, its status, a CNAME, and
// the removal of the app and of the router.
func kubernetesRouterGateway() ExecFlow {
	flow := ExecFlow{
		matrix: map[string]string{
			"pool": "poolnames",
		},
		requires: []string{"team", "poolnames"},
		parallel: true,
	}
	flow.forward = func(c *check.C, env *Environment) {
		cwd, err := os.Getwd()
		c.Assert(err, check.IsNil)
		appName := slugifyName(fmt.Sprintf("gateway-%s-iapp", env.Get("pool")))
		gatewayRouter := slugifyName(fmt.Sprintf("gateway-%s", env.Get("pool")))

		res := T("router", "add", gatewayRouter, "api", "--config", gatewayRouterConfig).Run(env)
		c.Assert(res, ResultOk)
		r := findRouter(c, gatewayRouter, env)
		c.Assert(r, check.NotNil, check.Commentf("router %s is not in the router list", gatewayRouter))
		c.Assert(r.Type, check.Equals, "api")

		res = T("app", "create", appName, "python-iplat", "-t", "{{.team}}", "-o", "{{.pool}}", "--router", gatewayRouter).Run(env)
		c.Assert(res, ResultOk)
		res = T("app", "deploy", "-a", appName, path.Join(cwd, "fixtures", "versions-app")).Run(env)
		c.Assert(res, ResultOk)

		address := waitAppRouterAddress(c, appName, gatewayRouter, env)
		c.Assert(address, check.Equals, "http://"+appName+".cloud.127.0.0.1.nip.io")
		waitCurlGateway(c, address, env)
		waitAppRouterReady(c, appName, gatewayRouter, env)

		routes := appHTTPRoutes(c, appName, env)
		c.Assert(routes, check.HasLen, 1)
		route := routes[0]
		c.Assert(route.Spec.Hostnames, check.DeepEquals, []string{appName + ".cloud.127.0.0.1.nip.io"})
		c.Assert(route.Spec.ParentRefs, check.HasLen, 1)
		c.Assert(route.Spec.ParentRefs[0].Name, check.Equals, "contour")
		c.Assert(route.Spec.ParentRefs[0].Namespace, check.Equals, "projectcontour")
		// With http-only, the route attaches to every listener of the Gateway.
		c.Assert(route.Spec.ParentRefs[0].SectionName, check.IsNil)

		cname := appName + "." + ingressCNameDomain
		res = T("cname", "add", cname, "-a", appName).Run(env)
		c.Assert(res, ResultOk)
		waitCurlGateway(c, "http://"+cname, env)
		c.Assert(hostHTTPRoutes(c, cname, env), check.HasLen, 1)
		res = T("cname", "remove", cname, "-a", appName).Run(env)
		c.Assert(res, ResultOk)
		ok := retry(time.Minute, func() bool { return len(hostHTTPRoutes(c, cname, env)) == 0 })
		c.Assert(ok, check.Equals, true, check.Commentf("the HTTPRoute of %s is still there", cname))

		res = T("app", "remove", "-y", "-a", appName).Run(env)
		c.Assert(res, ResultOk)
		ok = retry(time.Minute, func() bool { return len(appHTTPRoutes(c, appName, env)) == 0 })
		c.Assert(ok, check.Equals, true, check.Commentf("the HTTPRoutes of %s are still there", appName))

		res = T("router", "remove", gatewayRouter).Run(env)
		c.Assert(res, ResultOk)
		c.Assert(findRouter(c, gatewayRouter, env), check.IsNil)
	}
	flow.backward = func(c *check.C, env *Environment) {
		res := T("app", "remove", "-y", "-a", slugifyName(fmt.Sprintf("gateway-%s-iapp", env.Get("pool")))).Run(env)
		c.Check(res, ResultOk)
		res = T("router", "remove", slugifyName(fmt.Sprintf("gateway-%s", env.Get("pool")))).Run(env)
		c.Check(res, ResultOk)
	}
	return flow
}

// waitCurlGateway runs curl on an address of the gateway router. The address
// has no port, so curl connects to the port-forward of Envoy instead.
func waitCurlGateway(c *check.C, address string, env *Environment) {
	u, err := url.Parse(address)
	c.Assert(err, check.IsNil)
	cmd := NewCommand("curl", "-m5", "-sSf", "--connect-to", u.Hostname()+":80:127.0.0.1:"+ingressHTTPPort, address)
	var res *Result
	ok := retry(5*time.Minute, func() bool {
		res = cmd.Run(env)
		return res.ExitCode == 0
	})
	c.Assert(ok, check.Equals, true, check.Commentf("invalid result: %v", res))
}

func waitAppRouterReady(c *check.C, appName, routerName string, env *Environment) {
	var status string
	ok := retry(5*time.Minute, func() bool {
		appInfo := getAppInfo(c, appName, env)
		for _, r := range appInfo.Routers {
			if r.Name == routerName {
				status = r.Status
			}
		}
		return status == "ready"
	})
	c.Assert(ok, check.Equals, true, check.Commentf("router %s of app %s has status %q after 5 minutes", routerName, appName, status))
}

func listHTTPRoutes(c *check.C, env *Environment, args ...string) []httpRoute {
	res := K(append([]string{"get", "httproute", "-A", "-o", "json"}, args...)...).Run(env)
	c.Assert(res, ResultOk)
	var list struct {
		Items []httpRoute `json:"items"`
	}
	c.Assert(json.Unmarshal(res.Stdout.Bytes(), &list), check.IsNil)
	return list.Items
}

// appHTTPRoutes returns the HTTPRoutes of the app, without the CNAME routes.
func appHTTPRoutes(c *check.C, appName string, env *Environment) []httpRoute {
	return listHTTPRoutes(c, env, "-l", "tsuru.io/app-name="+appName+",!router.tsuru.io/is-cname")
}

func hostHTTPRoutes(c *check.C, host string, env *Environment) []httpRoute {
	var routes []httpRoute
	for _, route := range listHTTPRoutes(c, env) {
		if slices.Contains(route.Spec.Hostnames, host) {
			routes = append(routes, route)
		}
	}
	return routes
}
