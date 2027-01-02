# Proof of concept: `--new-version` on Argo Rollouts

This folder holds the proof of concept of the study "`tsuru app deploy
--new-version` on Argo Rollouts". The study text is in
[wpjunior/tsuru issue 29](https://github.com/wpjunior/tsuru/issues/29). The
test ran on 2027-01-02 on kind with Kubernetes v1.37.0, Argo Rollouts v1.11.0
and KEDA 2.21.2.

Seven of the eight tests passed. The way back from a Rollout to a Deployment
failed in the order that the study had, and the corrected order passed.

## Files

| File | Content |
| --- | --- |
| `01-app.yaml` | What tsuru creates for one process: Deployment, base Service and PDB that select `tsuru.io/is-routable=true`, and a client pod |
| `02-rollout.yaml` | The Rollout: `workloadRef` to the Deployment, `scaleDown: progressively`, `is-routable` as ephemeral metadata |
| `03-size-test.yaml` | A Rollout of 151 replicas whose pods never schedule, for the canary size |
| `04-keda.yaml` | A KEDA ScaledObject on the Rollout, driven by a count of `load` pods |
| `05-envtest.yaml` | A pod that shows how `env` and `envFrom` interact |
| `lib.sh` | Helpers: traffic split per ReplicaSet, failure probe, Rollout status |
| `steps.sh` | One function per test, in the order of the run |
| `godeps.sh` | The Go dependency test |
| `results/` | The output of each test on 2027-01-02 |

## Run it

You need docker, kind, kubectl and helm, and about 4 CPUs and 8 GiB for
docker.

```bash
./steps.sh
```

The script creates the kind cluster `argo-poc` with its own kubeconfig
(`$KUBECONFIG`, or `~/.kube/kind-argo-poc`), so your current context does not
change. Each test starts from the state that the test before it left, so run
the tests in order. `./steps.sh <name>` runs only the named tests.

`./godeps.sh` needs go. It builds `tsurud` from a copy of `origin/main`
(`REF=<ref>` to change it), before and after it adds the typed Argo Rollouts
client.

To delete the cluster, run `kind delete cluster --name argo-poc`.

## Results

"Failed requests" counts the requests of a client that sent one request every
100 ms through the base Service during the change.

| # | Test | Result | Output |
| --- | --- | --- | --- |
| 1 | Routable flag as ephemeral metadata, in place, traffic follows | Pass, 0 failed requests | `01-ephemeral-metadata.txt`, `01d-promote.txt` |
| 2 | Canary size through rewritten steps | Pass, 0 failed requests | `02-step-rewrite.txt`, `02e-canary-size-151.txt` |
| 3 | KEDA on a Rollout paused past its progress deadline | Pass | `03-keda.txt` |
| 4 | Migration from the Deployment with `workloadRef` | Pass, 0 failed requests | `04a-migration.txt` |
| 4 | Way back to the Deployment | Fail in the first order, pass in the corrected order | `04b-way-back.txt`, `04d-way-back-fixed.txt` |
| 4 | Failure path of the conversion | Fail without `scaleDown: never`, pass with it | `04e-conversion-failure-path.txt`, `04f-conversion-failure-path-fixed.txt` |
| 5 | `envFrom` and `restartAt` reach both versions | Pass, 0 failed requests | `05-envfrom-restartat.txt`, `05d-inline-env.txt`, `05e-env-precedence.txt` |
| 6 | Abort, then the stable template back | Pass, 0 failed requests | `06-abort.txt` |
| 7 | `app stop` and `app start` during a pause | Pass | `07-stop-start.txt` |
| 8 | Go dependency of the typed client | 57 new modules, a `replace` directive, +2.7 MB | `08-go-deps.txt` |

## Limits

- The tsuru routers did not run. The traffic went through the ClusterIP of the
  base Service.
- The pauses lasted minutes, not hours or days.
- kind has no metrics-server, so an HPA on CPU was not tested. KEDA creates an
  HPA, so the test used the same scale path.
- The env test used a ConfigMap, not a Secret.
- The preStop sleep of 5 seconds hides short gaps from the client, so the
  ReplicaSet scale events were read too.
- `steps.sh` collects the commands of the run. Only `05e-env-precedence` ran
  again from the script. The other tests ran as the same commands, typed one
  block at a time.
