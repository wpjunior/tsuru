# Store private environment variables in a trusted secret service

- **Prior work:** [#2567](https://github.com/tsuru/tsuru/pull/2567) by Claudio Netto (env var service refactor)

## Summary

Add an opt-in `SecretStorage` interface to tsuru. When enabled, the values of
private environment variables of apps and jobs are stored in an external secret
service instead of MongoDB. HashiCorp Vault (KV v2) is the first backend. The
default is a no-op implementation, so installations that do not opt in behave
exactly as they do today.

## Motivation

Private environment variables (`Public=false`) are stored in plain at MongoDB:

| Collection | Field                                                     |
|------------|-----------------------------------------------------------|
| `apps`     | `env`, `serviceenvs`                                      |
| `jobs`     | `envs`, `serviceenvs`                                     |
| `events`   | `startcustomdata` of deploy events (embeds the whole app) |

Masking happens only on API output (`app/security.go`, `api/event.go`). Anyone
with read access to the database, a replica, a dump or a backup can read every
secret of every app.

## Goals

- Private env var values are not at rest in MongoDB once an installation opts in
  and enables pruning.
- No breaking change: API, CLI, Terraform provider and provisioner behaviour are
  unchanged, and nothing changes at all without opt-in.
- Running workloads never depend on the secret service.
- The secret service is not a single point of failure. If it is unavailable,
  only the operations that change secrets are blocked. Deploy, restart and
  rollback continue with the values that are already in the cluster.

## Non-goals

- Protecting secrets inside the cluster. tsuru keeps materializing a Kubernetes
  `Secret` per app; etcd encryption at rest and namespace RBAC are the cluster
  operator's responsibility.
- Other credentials held by tsuru (cluster credentials, team tokens, registry
  credentials). Future work.
- Write-only secrets. `GET /apps/{app}/env` keeps returning private values to
  callers with `app.read.env`.
- Automatic rotation and dynamic secrets.
- Mapping tsuru teams to Vault policies. tsuru RBAC remains the only authority.

## Design

### Interface

    A new service is registered in `servicemanager`, next to the existing ones:

```go
// types/secret/secret.go
type SecretStorage interface {
    // Enabled reports whether values must be kept out of the database.
    Enabled() bool
    // Get returns all key/value pairs stored at path.
    Get(ctx context.Context, path string) (map[string]string, error)
    // Put replaces the whole content of path.
    Put(ctx context.Context, path string, values map[string]string) error
    // Delete permanently removes path and all of its versions.
    Delete(ctx context.Context, path string) error
}
```

Implementations:

- **noop** (default): `Enabled()` returns `false`; callers take today's code
  path and never call the other methods.
- **vault**: KV v2.

`Put` replaces the full set, so unsetting a variable is a `Put` without it.

### Configuration

```yaml
secrets:
  storage: vault        # default: unset (noop)
  prune-mongodb: false  # safeguard, see "Rollout"
  vault:
    address: https://vault.example.com
    mount: secret
    path-prefix: tsuru
    auth:
      method: kubernetes  # "token" (VAULT_TOKEN) for development and tests
      role: tsurud
```

The opt-in is global per installation. There is no per-pool, per-app or
per-variable switch, and no new API field.

tsurud authenticates with a single identity that has full access to the
configured prefix.

### Layout in Vault

One KV v2 secret per owner; each env var is a key.

| Path                                                | Content                  |
|-----------------------------------------------------|--------------------------|
| `<prefix>/apps/<app>`                               | app private envs         |
| `<prefix>/apps/<app>/services/<service>/<instance>` | private envs from a bind |
| `<prefix>/jobs/<job>`                               | job private envs         |
| `<prefix>/jobs/<job>/services/<service>/<instance>` | private envs from a bind |

Service envs get their own path because two instances may export the same
variable name.

### What stays in MongoDB

The env var records stay in MongoDB with `Name`, `Public`, `ManagedBy` and
`Alias`. Names are not secret, and listing, `PruneUnused` and `ManagedBy`
handling keep working without the secret service. Public variables are never
sent to the secret service.

A marker is added to the app and job documents:

```go
SecretStorage *struct {
    Backend string // "vault"
    Pruned  bool   // true when private values were removed from MongoDB
}
```

The marker is needed because an empty `Value` cannot be told apart from a
legitimately empty variable.

### Read path

Used by `env get`, deploy, restart and anything else that needs values:

| Storage | Marker                  | Source of private values                                  |
|---------|-------------------------|-----------------------------------------------------------|
| noop    | absent                  | MongoDB (today's behaviour)                               |
| noop    | present, `Pruned=false` | MongoDB                                                   |
| noop    | present, `Pruned=true`  | **error**: values are in a backend that is not configured |
| enabled | absent                  | MongoDB (not migrated yet)                                |
| enabled | present                 | secret service                                            |

In the last row, every private variable that MongoDB lists for the owner must
be in the secret service. If one is missing, the operation fails with an error
that names the variable. tsurud never uses an empty value in its place.

### Stale values when the secret service is unavailable

This section comes from the review in
[#2958](https://github.com/tsuru/tsuru/issues/2958#issuecomment-7851031872).

tsuru already keeps a copy of the private values in the cluster: the Kubernetes
`Secret` of each deployment and of each job (see "Delivery to workloads"). If
`Get` returns an error in the last row of the read path table, tsurud uses that
copy and the operation continues. This applies to the operations that deliver
values to a workload: deploy (the build step included), restart, rollback, and
any other operation that writes the deployment or the cron job again.

The rules of the fallback:

- Any error from `Get` starts the fallback. tsurud does not distinguish an
  outage from a refused request, such as a wrong policy or an expired token.
  The warning and the log show the error from the secret service.
- MongoDB still decides which variables the workload gets, because the names
  stay in MongoDB. The `Secret` gives only the values.
- tsurud reads the `Secret` of the same deployment. If that `Secret` does not
  exist (a new process, or a new version that runs next to the old one), tsurud
  reads another `Secret` of the same app.
- If the cluster has no `Secret` for the owner, the operation fails. This is
  the case for the first deploy and for an app that moves to another cluster.
- If a private variable is in MongoDB but not in the `Secret`, the operation
  fails with an error that names the variable. tsurud never injects an empty
  value in its place.
- The fallback never writes to the secret service or to MongoDB.
- `env get` does not use the fallback. It fails, because the API must never
  show an old value as the current one.
- The fallback is for a failed `Get` only. A pruned owner with no configured
  backend (third row of the read path table) is a configuration error and
  still fails.

The values in the `Secret` can be older than the values in the secret service.
Writes are blocked during the outage, so the only possible difference is a
change that was made before the outage with `--no-restart` and not yet
delivered. tsurud does not reconcile after the outage. The next deploy or
restart reads the secret service and updates the `Secret`.

tsurud tells the user and the operator each time it uses the fallback:

- The output of the operation shows a warning, and the event log keeps it. The
  warning says that the secret service is unavailable, that the operation uses
  the private values already in the cluster, and that these values can be out
  of date.
- tsurud logs the error from the secret service and increments a Prometheus
  counter, so that operators can alert on it.

### Write path and migration

Migration is lazy and per owner. It happens on the first write after opt-in:
`SetEnvs`, `UnsetEnvs`, `AddInstance` and `RemoveInstance`, for apps and jobs.

On every write while the storage is enabled:

1. Build the full resulting set of private values for the owner (app envs and
   every service instance), reading current values through the read path.
2. `Put` each path in the secret service.
3. Update MongoDB:
   - `prune-mongodb: false` — write values as today and set the marker with
     `Pruned=false` (dual write).
   - `prune-mongodb: true` — write records with empty private values and set
     the marker with `Pruned=true`.

The first write migrates all private variables of the owner, not only the ones
being changed, so an owner is either fully migrated or not migrated.

"All" has no exception. App creation stores `TSURU_APPNAME` and `TSURU_APPDIR`
as private variables, so the migration sends them too. tsurud computes these
two values again at deploy time and does not use the stored copies. But if a
private variable is missing in the secret service, the read path still fails.
A migration that skips them breaks every deploy, restart and `env get` of the
owner.

The secret service is written first. If the MongoDB update fails, the operation
returns an error and the user retries; the secret service keeps at most one
extra version. There is no distributed transaction and no KV check-and-set:
the tsuru event lock already serializes writes per app.

Owners that never receive an env write stay in MongoDB. Any `env set` forces
the migration.

### Delivery to workloads

Unchanged. At deploy time tsurud resolves the values through the read path and
writes the Kubernetes `Secret` that pods reference with `SecretKeyRef`
(`provision/kubernetes/deploy.go`, `provision/kubernetes/job.go`). No operator,
agent or CSI driver is added to the clusters.

Clusters configured with `disable-secrets` keep receiving private values inline
in the pod spec. This RFC does not change that. tsurud writes the `Secret` in
these clusters too, so the fallback for stale values works there.

### Events

Deploy events persist the full app, including env values, in
`startcustomdata`. With the storage enabled, private values are removed before
the event is persisted, instead of only being masked on read. Existing events
are not rewritten; operators should expire or purge old deploy events.

`env set` events already exclude private values.

### Lifecycle

- Removing an app or job deletes its paths and all versions in the secret
  service. This is irreversible.
- Unbinding a service instance deletes that instance's path.
- There is no app rename in tsuru, so paths never move.

### Failure behaviour

The secret service is **not** in the critical path of running workloads. It is
in the critical path only for the operations that change secrets and for
`env get`.

| Secret service down                                               | Effect                                                                     |
|-------------------------------------------------------------------|----------------------------------------------------------------------------|
| Running apps and jobs, autoscale, pod restarts by Kubernetes      | Not affected: values are already in the Kubernetes `Secret`                |
| `env set`, `env unset`, bind, unbind                              | Fail with a clear error                                                    |
| `env get` of a migrated owner                                     | Fails with a clear error                                                   |
| Deploy, restart, rollback of a migrated owner                     | Continue with the stale values of the Kubernetes `Secret` and show a warning |
| Deploy, restart, rollback with no `Secret` of the owner in the cluster | Fail with a clear error                                               |

Writes fail closed: there is no fallback write to MongoDB. tsurud keeps no
in-memory cache of values. The only stale source is the Kubernetes `Secret`.
The section about stale values gives the rules.

### Audit

Access to values is recorded by the Vault audit log (as the tsurud identity).
Who changed which variable names of which app remains recorded by tsuru events.

## Rollout

1. **Phase 1 — dual write.** Set `secrets:storage: vault` with
   `prune-mongodb: false`. Owners migrate as they are written; values are read
   from Vault and still mirrored in MongoDB. Rollback: unset `secrets:storage`.
2. **Phase 2 — prune.** Set `prune-mongodb: true`. Each owner is pruned on its
   next env write.
3. **Leaving after phase 2.** Set `prune-mongodb: false`, write to every pruned
   owner (values are mirrored back and `Pruned` becomes `false`), then unset
   `secrets:storage`. Disabling the storage while pruned owners exist makes
   their deploys and `env get` fail with an explicit error rather than
   injecting empty values.

State of each owner (app or job) through the rollout. Transitions happen only
on an env write to that owner (`SetEnvs`, `UnsetEnvs`, `AddInstance`,
`RemoveInstance`), except the ones caused by unsetting `secrets:storage`:

```mermaid
stateDiagram-v2
    direction LR

    Legacy: Legacy
    Legacy: values in MongoDB
    Legacy: no marker

    DualWrite: Dual write
    DualWrite: values in Vault and MongoDB
    DualWrite: marker Pruned=false

    Pruned: Pruned
    Pruned: values only in Vault
    Pruned: marker Pruned=true

    Broken: Error on deploy and env get
    Broken: backend not configured

    [*] --> Legacy
    Legacy --> DualWrite: env write, prune-mongodb false
    Legacy --> Pruned: env write, prune-mongodb true
    DualWrite --> Pruned: env write, prune-mongodb true
    Pruned --> DualWrite: env write, prune-mongodb false
    DualWrite --> Legacy: storage unset, MongoDB is read again
    Pruned --> Broken: storage unset
    Broken --> Pruned: storage set again
```

## Alternatives considered

### Kubernetes `Secret` as the source of truth

tsuru already writes a `Secret` per app, so this alternative needs no new
service. This RFC rejects it for these reasons:

- The `Secret` lives in the cluster of the app, so a move of an app between
  pools or clusters requires a copy of the secrets across clusters.
- Apps and jobs can have env vars before their first deploy.
- `env get` depends on the availability of every workload cluster.

This alternative also moves the at-rest problem to etcd and does not solve it.

The `Secret` is still useful as a stale copy. If the secret service is
unavailable, this RFC reads the values from it. The first and second reasons
above are the limits of that fallback.

### Envelope encryption in MongoDB

This alternative keeps the values in MongoDB and encrypts them. The encryption
key is stored in a key management service (KMS), which is an external service
that protects keys and controls who can use them. It is cheaper to operate than
Vault and it addresses the same threat. It is not the first backend for two
reasons. First, every dump and backup still contains all the secrets in
encrypted form, so the secrets are only as safe as the key. Second, MongoDB
keeps no version history and no record of who read a secret. This alternative
fits behind the same `SecretStorage` interface, so it can be added later as
another backend.

### Workloads fetch secrets directly (External Secrets Operator, Vault Agent, CSI)

Pods or an in-cluster operator would read from Vault, and tsurud would never
handle values at deploy time. Rejected because it requires a new component in
every cluster, changes the provisioner, and puts Vault in the critical path of
pod startup, which violates the goal that running workloads never depend on the
secret service.


### Bulk migration command

A `tsurud migrate` step that moves every owner at once. Rejected in favour of
lazy migration on first write, which needs no maintenance window and limits the
blast radius of a bad configuration to the apps being changed. Kept as future
work in case convergence is too slow.


## Testing

- An in-memory fake of `SecretStorage` in `servicemanager/mock`, used by the
  existing suites.
- The read path table and the write/migration steps are covered with the fake
  for both values of `prune-mongodb`.
- The fallback for stale values is covered with a fake that returns an error
  on `Get` and the fake Kubernetes client: `Secret` present, `Secret` absent,
  and a variable that is missing in the `Secret`. The tests make sure that the
  warning is in the output of the operation.
- The Vault backend has integration tests against `vault server -dev` in CI.

## Timeline

The implementation is a linear sequence of small pull requests (PRs). Each PR
builds on the PR before it and merges only after that PR. Each PR passes the
existing test suites and changes nothing for an installation that does not opt
in.

1. `SecretStorage` interface, noop implementation, in-memory fake, marker field
   on apps and jobs.
2. Read path for apps: one function resolves private values according to the
   read path table.
3. Read path for jobs.
4. Write path for app envs: `SetEnvs` and `UnsetEnvs` with migration, dual
   write and prune.
5. Write path for app binds: `AddInstance` and `RemoveInstance`, one path per
   service instance.
6. Write path for jobs: envs and binds.
7. Lifecycle: the removal of an app or job deletes its paths.
8. Events: private values are removed from deploy events before they are
   persisted.
9. Vault backend: KV v2 client, `secrets:` configuration, authentication,
   integration tests.
10. Stale values: when `Get` fails, deploy, restart and rollback of apps and
    jobs read the Kubernetes `Secret`, with the warning, the log and the
    counter.

After PR 10, an installation can start phase 1 of the rollout.
