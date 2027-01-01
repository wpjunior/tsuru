// Copyright 2027 tsuru authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package integration

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	appTypes "github.com/tsuru/tsuru/types/app"
	routerTypes "github.com/tsuru/tsuru/types/router"
	check "gopkg.in/check.v1"
	networkingV1 "k8s.io/api/networking/v1"
)

// The apps reach Contour through the port-forward of
// scripts/localkube-integration.sh, and nip.io resolves every host below to
// 127.0.0.1.
const (
	ingressRouterName   = "contour"
	ingressRouterConfig = `'{"ingress-class": "contour", "use-ingress-class-name": true, "ingress-domain": "cloud.127.0.0.1.nip.io", "ingress-http-port": 8890}'`
	ingressCNameDomain  = "cname.127.0.0.1.nip.io"
	ingressHTTPPort     = "8890"
)

// kubernetesIngressRouterAdd adds the kubernetes-ingress router that every app
// of the suite uses. If TSURU_INTEGRATION_ingressrouter is set, the flow is
// skipped and the apps use that router.
func kubernetesIngressRouterAdd() ExecFlow {
	flow := ExecFlow{
		provides: []string{"ingressrouter"},
	}
	flow.forward = func(c *check.C, env *Environment) {
		res := T("router", "add", ingressRouterName, "kubernetes-ingress", "--config", ingressRouterConfig).Run(env)
		c.Assert(res, ResultOk)
		r := findRouter(c, ingressRouterName, env)
		c.Assert(r, check.NotNil, check.Commentf("router %s is not in the router list", ingressRouterName))
		c.Assert(r.Type, check.Equals, "kubernetes-ingress")
		c.Assert(r.Dynamic, check.Equals, true)
		c.Assert(r.Config["ingress-class"], check.Equals, "contour")
		env.Set("ingressrouter", ingressRouterName)
	}
	flow.backward = func(c *check.C, env *Environment) {
		res := T("router", "remove", ingressRouterName).Run(env)
		c.Check(res, ResultOk)
	}
	return flow
}

// kubernetesRouters tests the kubernetes-ingress router with a CNAME and a
// certificate, and the kubernetes-loadbalancer router from router add to
// router remove.
func kubernetesRouters() ExecFlow {
	flow := ExecFlow{
		matrix: map[string]string{
			"pool": "poolnames",
		},
		requires: []string{"team", "poolnames", "ingressrouter"},
		parallel: true,
	}
	flow.forward = func(c *check.C, env *Environment) {
		cwd, err := os.Getwd()
		c.Assert(err, check.IsNil)
		appName := slugifyName(fmt.Sprintf("routers-%s-iapp", env.Get("pool")))
		lbRouter := slugifyName(fmt.Sprintf("lb-%s", env.Get("pool")))

		res := T("app", "create", appName, "python-iplat", "-t", "{{.team}}", "-o", "{{.pool}}", "--router", "{{.ingressrouter}}").Run(env)
		c.Assert(res, ResultOk)
		res = T("app", "deploy", "-a", appName, path.Join(cwd, "fixtures", "versions-app")).Run(env)
		c.Assert(res, ResultOk)

		address := waitAppRouterAddress(c, appName, env.Get("ingressrouter"), env)
		waitCurl(c, "http://"+address, env)

		cname := appName + "." + ingressCNameDomain
		res = T("cname", "add", cname, "-a", appName).Run(env)
		c.Assert(res, ResultOk)
		waitCurl(c, "http://"+cname+":"+ingressHTTPPort, env)

		certFile, keyFile := selfSignedCertificate(c, cname)
		res = T("certificate", "set", "-a", appName, "-c", cname, certFile, keyFile).Run(env)
		c.Assert(res, ResultOk)
		namespace, secretName := ingressTLSSecret(c, cname, env)
		c.Assert(secretName, check.Not(check.Equals), "", check.Commentf("no Ingress has TLS for %s", cname))
		res = K("get", "secret", "-n", namespace, secretName).Run(env)
		c.Assert(res, ResultOk)

		res = T("certificate", "unset", "-a", appName, "-c", cname).Run(env)
		c.Assert(res, ResultOk)
		_, tlsSecret := ingressTLSSecret(c, cname, env)
		c.Assert(tlsSecret, check.Equals, "")
		res = K("get", "secret", "-n", namespace, secretName).Run(env)
		c.Assert(res, ResultMatches, Expected{ExitCode: 1, Stderr: `(?s).*NotFound.*`})

		res = T("cname", "remove", cname, "-a", appName).Run(env)
		c.Assert(res, ResultOk)

		// The update runs before the app uses the router, so the Service gets
		// the exposed port of the update and not the default port 80.
		res = T("router", "add", lbRouter, "kubernetes-loadbalancer").Run(env)
		c.Assert(res, ResultOk)
		res = T("router", "update", lbRouter, "kubernetes-loadbalancer", "--config", `'{"default-opts": {"exposed-port": "8080"}}'`).Run(env)
		c.Assert(res, ResultOk)
		r := findRouter(c, lbRouter, env)
		c.Assert(r, check.NotNil, check.Commentf("router %s is not in the router list", lbRouter))
		c.Assert(r.Type, check.Equals, "kubernetes-loadbalancer")
		c.Assert(r.Config["default-opts"], check.DeepEquals, map[string]any{"exposed-port": "8080"})
		res = T("app", "router", "add", lbRouter, "-a", appName).Run(env)
		c.Assert(res, ResultOk)
		address = waitAppRouterAddress(c, appName, lbRouter, env)
		c.Assert(strings.HasSuffix(address, ":8080"), check.Equals, true, check.Commentf("address: %s", address))
		waitCurl(c, "http://"+address, env)

		lbServices := K("get", "service", "-A", "-l", "tsuru.io/router-lb=true,tsuru.io/app-name="+appName, "-o", "name")
		res = lbServices.Run(env)
		c.Assert(res, ResultOk)
		c.Assert(strings.TrimSpace(res.Stdout.String()), check.Not(check.Equals), "")
		res = T("app", "router", "remove", lbRouter, "-a", appName).Run(env)
		c.Assert(res, ResultOk)
		res = lbServices.Run(env)
		c.Assert(res, ResultOk)
		c.Assert(strings.TrimSpace(res.Stdout.String()), check.Equals, "")

		res = T("router", "remove", lbRouter).Run(env)
		c.Assert(res, ResultOk)
		c.Assert(findRouter(c, lbRouter, env), check.IsNil)

		res = T("app", "remove", "-y", "-a", appName).Run(env)
		c.Assert(res, ResultOk)
	}
	flow.backward = func(c *check.C, env *Environment) {
		res := T("app", "remove", "-y", "-a", slugifyName(fmt.Sprintf("routers-%s-iapp", env.Get("pool")))).Run(env)
		c.Check(res, ResultOk)
		res = T("router", "remove", slugifyName(fmt.Sprintf("lb-%s", env.Get("pool")))).Run(env)
		c.Check(res, ResultOk)
	}
	return flow
}

// waitAppRouterAddress waits for the first address of one router of the app.
// checkAppExternallyAddressable accepts only apps with one router.
func waitAppRouterAddress(c *check.C, appName, routerName string, env *Environment) string {
	var address string
	ok := retry(5*time.Minute, func() bool {
		appInfo, ready := checkAppReady(c, appName, env)
		if !ready {
			return false
		}
		i := slices.IndexFunc(appInfo.Routers, func(r appTypes.AppRouter) bool { return r.Name == routerName })
		if i < 0 || len(appInfo.Routers[i].Addresses) == 0 || appInfo.Routers[i].Addresses[0] == "" {
			fmt.Printf("DEBUG: app %s has no address on router %s yet\n", appName, routerName)
			return false
		}
		address = appInfo.Routers[i].Addresses[0]
		return true
	})
	c.Assert(ok, check.Equals, true, check.Commentf("app %s has no address on router %s after 5 minutes", appName, routerName))
	return address
}

// findRouter returns the router from "tsuru router list --json", or nil if
// the list does not have it.
func findRouter(c *check.C, name string, env *Environment) *routerTypes.PlanRouter {
	res := T("router", "list", "--json").Run(env)
	c.Assert(res, ResultOk)
	var routers []routerTypes.PlanRouter
	c.Assert(json.Unmarshal(res.Stdout.Bytes(), &routers), check.IsNil, check.Commentf("output: %s", res.Stdout.String()))
	i := slices.IndexFunc(routers, func(r routerTypes.PlanRouter) bool { return r.Name == name })
	if i < 0 {
		return nil
	}
	return &routers[i]
}

func waitCurl(c *check.C, url string, env *Environment) {
	cmd := NewCommand("curl", "-m5", "-sSf", url)
	var res *Result
	ok := retry(5*time.Minute, func() bool {
		res = cmd.Run(env)
		return res.ExitCode == 0
	})
	c.Assert(ok, check.Equals, true, check.Commentf("invalid result: %v", res))
}

// ingressTLSSecret returns the namespace and the TLS secret of the Ingress
// with a TLS entry for host. The secret is empty if no Ingress has one.
func ingressTLSSecret(c *check.C, host string, env *Environment) (string, string) {
	res := K("get", "ingress", "-A", "-o", "json").Run(env)
	c.Assert(res, ResultOk)
	var ingresses networkingV1.IngressList
	c.Assert(json.Unmarshal(res.Stdout.Bytes(), &ingresses), check.IsNil)
	for _, ingress := range ingresses.Items {
		for _, tls := range ingress.Spec.TLS {
			if slices.Contains(tls.Hosts, host) {
				return ingress.Namespace, tls.SecretName
			}
		}
	}
	return "", ""
}

// selfSignedCertificate writes a certificate and its key for host, and
// returns the paths of both files.
func selfSignedCertificate(c *check.C, host string) (string, string) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	c.Assert(err, check.IsNil)
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	c.Assert(err, check.IsNil)
	keyDER, err := x509.MarshalECPrivateKey(key)
	c.Assert(err, check.IsNil)
	dir := c.MkDir()
	certFile, keyFile := path.Join(dir, "cert.pem"), path.Join(dir, "key.pem")
	c.Assert(os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600), check.IsNil)
	c.Assert(os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600), check.IsNil)
	return certFile, keyFile
}
