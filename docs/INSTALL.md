# Installing MAYDAY

MAYDAY installs into an existing cluster. It does not rebuild the cluster,
change kubelet flags or restart workloads. You install three things: the
`StorageCheckpointPolicy` CRD, least-privilege RBAC, and one controller
Deployment.

## Install

### Helm (recommended)

```sh
helm install mayday charts/mayday -n mayday-system --create-namespace \
  --set image.repository=<registry>/mayday \
  --set image.tag=<tag>
```

The repository does not publish an image. Build one with
`make docker-build IMG=<registry>/mayday:<tag>` and push it first.

### Kustomize

```sh
make deploy IMG=<registry>/mayday:<tag>
```

`make install` only applies the CRDs; `make deploy` applies the controller and
RBAC as well.

The controller image runs as a non-root user with a read-only root filesystem.
The default resources are the Benchmark 4 budget in
[BUILD-NOTES.md](BUILD-NOTES.md): `50m`/`64Mi` requests,
`500m`/`256Mi` limits.

## Protect a workload

Create one Policy per workload:

```yaml
apiVersion: storage.mayday.dev/v1alpha1
kind: StorageCheckpointPolicy
metadata:
  name: image-service
  namespace: production
spec:
  selector:
    matchLabels:
      app: image-service
  pollInterval: "11s"
  storage:
    bucket: mayday-checkpoints
    endpoint: https://rgw.ceph.internal
    credentialsSecret: mayday-s3-credentials
  appEndpoint:
    port: 8080
    basePath: /mayday
  cleanupRoots:
    - /tmp/processed
    - /tmp/cache
```

- `selector` picks the Pods. `pollInterval` defaults to `10s`; `11s` drifts
  against the kubelet's housekeeping.
- `storage` is the S3-compatible checkpoint target. The controller passes the
  bucket/endpoint/secret name to the app; it never uploads checkpoint data
  itself.
- `appEndpoint` is the Section 11 contract. `cleanupRoots` is the app-relative
  root set the controller may ask the app to clean.

The Secret must exist in the workload namespace and be mounted or exported to
the app, for example:

```sh
kubectl -n production create secret generic mayday-s3-credentials \
  --from-literal=access-key=... --from-literal=secret-key=...
```

The app reads the credentials. The controller only forwards the Secret name.

## Before MAYDAY can protect a Pod

- Set an `ephemeral-storage` request and limit on the workload. The limit is
  the risk threshold MAYDAY predicts against; the request keeps the Pod out of
  the front of the kubelet's eviction queue.
- Set a `sizeLimit` on the workload's `emptyDir`.
- Split the probes: readiness may fail while paused; liveness must not.
- Implement the Section 11 contract (`pause`/`resume`, `checkpoint`,
  `cleanupcandidates`, `cleanup`), or accept a warning-only install.

Without the endpoints MAYDAY still measures, publishes phase/usage/velocity/TTE
and emits events, but it cannot pause, checkpoint or clean up. That is useful
as a warning system, but it is not checkpointing. The controller logs a failed
app call and emits a warning event instead of pretending the action happened.

## Verify

```sh
kubectl get storagecheckpointpolicy image-service -n production \
  -o jsonpath='{.status}'
# expect: phase, observed usage, velocity, TTE, quality

kubectl describe pod -l app=image-service -n production
# events on phase transitions and actions
```

A healthy steady state is `phase: Normal` with a recent `measurementTime`. The
status also carries the checkpoint generation/state and the four-number
cleanup report once an incident has run.

## Upgrade

```sh
helm upgrade mayday charts/mayday -n mayday-system \
  --set image.repository=<registry>/mayday \
  --set image.tag=<new-tag>
```

CRDs in `charts/mayday/crds/` are installed on first install and are never
upgraded or deleted by Helm. After a chart upgrade that changes the CRD, re-apply
it explicitly:

```sh
make install
# or: kubectl apply -f config/crd/bases/storage.mayday.dev_storagecheckpointpolicies.yaml
```

Skipping this is not harmless: the API server silently drops new status fields,
and the controller rewrites status every poll. This bit the project at step 7.

## Uninstall

Delete Policies first, then the release:

```sh
kubectl delete storagecheckpointpolicy image-service -n production
helm uninstall mayday -n mayday-system
```

Workloads keep running; MAYDAY was only coordinating them. `helm uninstall`
does not remove the CRD. Remove it only when you also want to delete every
Policy:

```sh
kubectl delete crd storagecheckpointpolicies.storage.mayday.dev
```

## Overhead

Benchmark 4 measured a single controller with one Policy, a 10s poll, and one
then three protected Pods on one node:

| Protected Pods | CPU (avg) | Working set | API requests |
|---|---|---|---|
| 1 | 1.6m | 18Mi | 41.7/min |
| 3 | 1.7m | 19Mi | 41.1/min |

The Summary API is polled once per node, not once per Pod, so the marginal cost
of another Pod on the same node is effectively zero. About 36 requests/min are
fixed cost: leader-election lease renewals and one status write per poll. The
remaining ~6/min are the Summary reads. Steady state is well inside the 50m/64Mi
request budget.

Leader election is on by default because it makes rolling updates safe with one
replica. If you run a single replica and want the lease traffic gone, set
`leaderElection=false`; the chart then switches the Deployment to `Recreate` so
two controllers cannot overlap. The API rate drops to roughly 11/min. The full
method and numbers are in [BUILD-NOTES.md](BUILD-NOTES.md).
