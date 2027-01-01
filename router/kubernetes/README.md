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

A value of the wrong type is an error, for example a number in `instance` or the string `"true"` in `use-ingress-class-name`. `tsuru router-update` does not check the values, so a wrong value makes every call to the router fail until you correct it.

## Permissions

tsurud uses the credentials of each cluster, as the provisioner does. Before, kubernetes-router used its own credentials. So the cluster credentials in tsuru must allow these actions in the app namespaces:

| Resource | Actions |
|---|---|
| `ingresses` (`networking.k8s.io`) | get, create, update, delete |
| `secrets` | get, create, update, delete |
| `services` | get |
| `events` | list |
| `certificates` (`cert-manager.io`) | delete |
| `issuers` (`cert-manager.io`) | get |
| `clusterissuers` (`cert-manager.io`), cluster-wide | get |
| external issuers, such as `<name>.<kind>.<group>` | get |

The router also reads the API discovery of the cluster to find external issuers. The credentials that the provisioner uses usually have these permissions already, but make sure that they do before you migrate.

## Migrate from kubernetes-router

Set `instance` to the value that kubernetes-router got in the `X-Router-Instance` header. If the value is different, every object name changes, and the router creates a new Ingress for each app. The old Ingress objects are not deleted, because the router does not know their names, so two Ingress objects then have the same host. If the old router did not send the header, leave `instance` empty.

Do these steps for each router:

1. Make sure that the router's kubernetes-router uses `ingress` or `ingress-nginx` mode.
2. Write down the values of its flags, and the `X-Router-Instance` and `X-Router-Opt` values in the router's `headers` configuration.
3. Make sure that the cluster credentials in tsuru have the permissions in [Permissions](#permissions).
4. Run `tsuru router-update <name>` with the type `kubernetes-ingress` and the keys from the table above.
5. In the same update, send `api-url`, `headers`, `multi-cluster`, and `debug` as null. `tsuru router-update` merges the configuration and does not replace it, so old keys stay unless you clear them.
6. For a router defined in `tsuru.conf`, edit `routers:<name>` there instead.
7. Run `tsuru app-router-list` on a few apps, and make sure that the addresses and the status did not change.
8. Stop that kubernetes-router, or remove this router from it. kubernetes-router changes Ingress objects only when tsuru calls it, so it writes nothing after step 4. Do not stop it before step 4, because every router call fails until the update.

If the `-controller-modes` of kubernetes-router had `ingress-nginx` before `ingress`, for example `ingress-nginx,ingress`, its `ingress` mode also used the class `nginx` and the prefix `nginx.ingress.kubernetes.io`, whatever `-ingress-class` and `-ingress-annotations-prefix` were. So for a router in `ingress` mode on such a kubernetes-router, set `ingress-class` to `nginx` and `ingress-annotations-prefix` to `nginx.ingress.kubernetes.io`. If `ingress` came first, copy the flags as they are.

### Routers with `multi-cluster`

If the `api` router had `multi-cluster: true`, kubernetes-router ignored most of its flags for that router. It created the objects with an empty domain, so the app's `domain-suffix` opt decided the host. It also used no `-ingress-http-port`, no `-opts-to-ingress-annotations`, no `-k8s-labels`, and no `-k8s-annotations`. In `ingress` mode, it used no `-ingress-annotations-prefix`. The mode came from the path of `api-url`: `/api/ingress` is `ingress`, and `/api/nginx-ingress` is `ingress-nginx`.

So for such a router, set only these keys: `mode`, `instance`, `ingress-class`, `use-ingress-class-name`, `ingress-address-scheme`, `k8s-timeout`, and `default-opts`. Also set `ingress-domain` to empty. If you copy the other flags, the hosts, labels, and annotations of every Ingress change.

These rules apply only to a pool whose cluster sent its kubeconfig (`propagate-kubeconfig` is `true`) or at least one address. If the cluster sent neither, kubernetes-router used its local configuration with all its flags, as a router without `multi-cluster` does. A `kubernetes-ingress` router has one configuration for all its pools, so it cannot keep both behaviors. Before you migrate, look at the clusters of the router's pools with `tsuru cluster list`:

- If all the clusters sent a kubeconfig or an address, use the keys above.
- If none of them did, migrate the router as a router without `multi-cluster`, with all its flags.
- If the router has both kinds, set `ingress-domain` to empty, and set `domain-suffix` in `default-opts` to the old `-ingress-domain` value. The hosts of the local pools then stay the same. On the other pools, an app that sets its own `domain-suffix` opt keeps its host, but an app without that opt gets the old `-ingress-domain` as its domain. The local pools lose the port, labels, annotations, and opts-to-annotations of the old flags, because this router cannot set them for some pools only.

TLS support can also change. tsuru asked the `api` router for TLS support without the cluster headers, so kubernetes-router answered from its local configuration. For a router on `/api/nginx-ingress`, the local configuration has no mode with that name, so tsuru treated the router as having no TLS, and `tsuru certificate set` failed for its apps. For a router on `/api/ingress`, the answer depended on whether the local `-controller-modes` had `ingress`. A `kubernetes-ingress` router supports TLS unless `default-opts` sets `http-only` to `true`. So after the switch, certificate commands can work on apps where they failed before.

# kubernetes-loadbalancer router

The `kubernetes-loadbalancer` router manages one Service of type LoadBalancer for each app, in the cluster of the app's pool. It replaces kubernetes-router in `service` and `loadbalancer` mode, which are two names for the same mode. It creates the same Service with the same name, labels, annotations, and ports. So you can switch an existing `api` router to this type, and the Service of each app stays in place with its address.

This router has no TLS support, as that mode of kubernetes-router had none.

## Configuration

Create a router with `tsuru router-add`, the type `kubernetes-loadbalancer`, and the keys below. You can also define it in `tsuru.conf`, under `routers:<name>`, with `type: kubernetes-loadbalancer`.

| Key | Default | kubernetes-router source | Description |
|---|---|---|---|
| `instance` | empty | `X-Router-Instance` header | Part of the Service name, as in `<app>-router-lb-<instance>`. |
| `opts-to-label` | empty | `-opts-to-label` | A map from an opt name to a label name. The opt value becomes the label value. |
| `opts-to-label-doc` | empty | `-opts-to-label-doc` | A map from an opt name to its help text. |
| `pool-labels` | empty | `-pool-labels` | A map from a pool name to a map of labels. The router adds the labels to the Service of each app in that pool. |
| `k8s-labels` | empty | `-k8s-labels` | A map of labels to add to every Service. |
| `k8s-annotations` | empty | `-k8s-annotations` | A map of annotations to add to every Service. |
| `k8s-timeout` | `10s` | `-k8s-timeout` | The timeout of each Kubernetes request. |
| `default-opts` | empty | `X-Router-Opt` headers | A map of default opts. An opt that the app sets wins over the default. |

A value of the wrong type is an error, as it is for the `kubernetes-ingress` router.

## Permissions

The cluster credentials in tsuru must allow these actions in the app namespaces:

| Resource | Actions |
|---|---|
| `services` | get, create, update, delete |
| `events` | list |

## Migrate from kubernetes-router

Set `instance` to the value that kubernetes-router got in the `X-Router-Instance` header. If the value is different, the Service name changes, and the router creates a new Service for each app. A new Service gets a new load balancer with a new address, and the old Service is not deleted. If the old router did not send the header, leave `instance` empty.

Do these steps for each router:

1. Make sure that the router's kubernetes-router uses `service` or `loadbalancer` mode.
2. Write down the values of its flags, and the `X-Router-Instance` and `X-Router-Opt` values in the router's `headers` configuration.
3. Make sure that the cluster credentials in tsuru have the permissions in [Permissions](#permissions-1).
4. Run `tsuru router-update <name>` with the type `kubernetes-loadbalancer` and the keys from the table above.
5. In the same update, send `api-url`, `headers`, `multi-cluster`, and `debug` as null, because `tsuru router-update` merges the configuration.
6. For a router defined in `tsuru.conf`, edit `routers:<name>` there instead.
7. Run `tsuru app-router-list` on a few apps, and make sure that the addresses and the status did not change.
8. Stop that kubernetes-router, or remove this router from it. Do not stop it before step 4, because every router call fails until the update.

The router stores the opts of the app in the `router.tsuru.io/opts` annotation. kubernetes-router also stored the `X-Router-Opt` values and the ingress opts of the app there, and this router does not. So if the old router sent `X-Router-Opt` headers, the first call after the switch writes the annotation of each app again. This update does not change the load balancer.

### Routers with `multi-cluster`

If the `api` router had `multi-cluster: true`, and the cluster of the pool sent its kubeconfig or at least one address, kubernetes-router ignored `-opts-to-label`, `-opts-to-label-doc`, `-pool-labels`, `-k8s-labels`, and `-k8s-annotations` for that pool. So for such a router, set only `instance`, `k8s-timeout`, and `default-opts`. If you copy the other flags, the labels and annotations of every Service change.

If the cluster sent neither a kubeconfig nor an address, kubernetes-router used its local configuration with all its flags. A `kubernetes-loadbalancer` router has one configuration for all its pools, so a router with both kinds of pools cannot keep both behaviors. For such a router, use `pool-labels` to keep the labels of the local pools, and leave the other keys empty.
