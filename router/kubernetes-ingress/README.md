# kubernetes-ingress router

The `kubernetes-ingress` router manages Ingress objects in the cluster of the app's pool. tsurud writes the objects itself, so you do not run a kubernetes-router service.

This router replaces kubernetes-router in `ingress` and `ingress-nginx` mode. It creates the same objects with the same names, labels, and annotations. So you can switch an existing `api` router to this type, and the Ingress objects of your apps stay in place.

## Configuration

Create a router with `tsuru router-add`, the type `kubernetes-ingress`, and the keys below. You can also define it in `tsuru.conf`, under `routers:<name>`, with `type: kubernetes-ingress`.

| Key | Default | kubernetes-router source | Description |
|---|---|---|---|
| `mode` | `ingress` | `-controller-modes` | `ingress` or `ingress-nginx`. `ingress-nginx` sets `ingress-class` to `nginx` and `ingress-annotations-prefix` to `nginx.ingress.kubernetes.io`. |
| `instance` | empty | `X-Router-Instance` header | Part of every object name. |
| `ingress-domain` | `local` | `-ingress-domain` | The domain of the app address, as in `<app>.<ingress-domain>`. If you set it to empty, the app's `domain-suffix` opt decides the domain. |
| `ingress-class` | empty | `-ingress-class` | The default ingress class. |
| `use-ingress-class-name` | `false` | `-use-ingress-class-name` | If true, the class goes in `spec.ingressClassName` and not in an annotation. |
| `ingress-annotations-prefix` | empty | `-ingress-annotations-prefix` | The prefix of annotations made from opts. |
| `ingress-http-port` | `0` | `-ingress-http-port` | The port added to the app addresses. |
| `ingress-address-scheme` | empty | `-ingress-address-scheme` | The scheme added to the app addresses, for example `https`. |
| `opts-to-ingress-annotations` | empty | `-opts-to-ingress-annotations` | A map from an opt name to an annotation name. |
| `opts-to-ingress-annotations-doc` | empty | `-opts-to-ingress-annotations-doc` | A map from an opt name to its help text. |
| `k8s-labels` | empty | `-k8s-labels` | A map of labels to add to every object. |
| `k8s-annotations` | empty | `-k8s-annotations` | A map of annotations to add to every object. |
| `k8s-timeout` | `10s` | `-k8s-timeout` | The timeout of each Kubernetes request. |
| `default-opts` | empty | `X-Router-Opt` headers | A map of default opts. An opt that the app sets wins over the default. If `http-only` is `true`, the router has no TLS support. |

These kubernetes-router flags have no key: `-listen-addr`, `-cert-file`, `-key-file`, `-clusters-file`, and `-k8s-namespace`. tsurud finds the cluster from the app's pool and the namespace from the app.

## Migrate from kubernetes-router

Set `instance` to the value that kubernetes-router got in the `X-Router-Instance` header. If the value is different, every object name changes, and every Ingress is created again. If the old router did not send the header, leave `instance` empty.

Do these steps for each router:

1. Make sure that the router's kubernetes-router uses `ingress` or `ingress-nginx` mode.
2. Write down the values of its flags, and the `X-Router-Instance` and `X-Router-Opt` values in the router's `headers` configuration.
3. Stop that kubernetes-router, or remove this router from it. If both run, two writers change the same Ingress objects.
4. Run `tsuru router-update <name>` with the type `kubernetes-ingress` and the keys from the table above.
5. In the same update, send `api-url`, `headers`, `multi-cluster`, and `debug` as null. `tsuru router-update` merges the configuration and does not replace it, so old keys stay unless you clear them.
6. For a router defined in `tsuru.conf`, edit `routers:<name>` there instead.
7. Run `tsuru app-router-list` on a few apps, and make sure that the addresses and the status did not change.

### Routers with `multi-cluster`

If the `api` router had `multi-cluster: true`, kubernetes-router ignored most of its flags for that router. It created the objects with an empty domain, so the app's `domain-suffix` opt decided the host. It also used no `-ingress-http-port`, no `-opts-to-ingress-annotations`, no `-k8s-labels`, and no `-k8s-annotations`. In `ingress` mode, it used no `-ingress-annotations-prefix`. The mode came from the path of `api-url`: `/api/ingress` is `ingress`, and `/api/nginx-ingress` is `ingress-nginx`.

So for such a router, set only these keys: `mode`, `instance`, `ingress-class`, `use-ingress-class-name`, `ingress-address-scheme`, and `default-opts`. Also set `ingress-domain` to empty. If you copy the other flags, the hosts, labels, and annotations of every Ingress change.

These rules apply only to a pool whose cluster sent its kubeconfig (`propagate-kubeconfig` is `true`) or at least one address. If the cluster sent neither, kubernetes-router used its local configuration with all its flags, as a router without `multi-cluster` does. A `kubernetes-ingress` router has one configuration for all its pools, so it cannot keep both behaviors. Before you migrate, look at the clusters of the router's pools with `tsuru cluster list`:

- If all the clusters sent a kubeconfig or an address, use the keys above.
- If none of them did, migrate the router as a router without `multi-cluster`, with all its flags.
- If the router has both kinds, set `ingress-domain` to empty, and set `domain-suffix` in `default-opts` to the old `-ingress-domain` value. The hosts of the local pools then stay the same. On the other pools, an app that sets its own `domain-suffix` opt keeps its host, but an app without that opt gets the old `-ingress-domain` as its domain. The local pools lose the port, labels, annotations, and opts-to-annotations of the old flags, because this router cannot set them for some pools only.
