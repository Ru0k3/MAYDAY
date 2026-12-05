# Build notes

Environment and decisions recorded per the build guide (Section 2 "record every line",
Section 14.4 "verify on your cluster"). Keep this current as the build proceeds.

## Tool check (step 0)

| Tool | Version |
|---|---|
| Go | go1.27.4 |
| kubectl | v1.37.3 |
| kind | v0.33.0 |
| kubebuilder | v4.16.0 |
| helm | v4.3.2 |
| kustomize | v5.8.3 |
| docker | 29.10.0 |
| make | 4.4.1 |
| git | 2.56.1 |
| k3d | v5.9.0 |

Installed to `~/.local/bin` as release binaries (sudo needs a password on this host, so no
`pacman`).

## Local cluster

**kind does not work on this host.** Both `kindest/node:v1.37.0` and `v1.36.4` fail: kubeadm
times out waiting for the control plane because the kubelet hangs on `CreateContainer`
(`name ... is reserved ... another CreateContainer request is in progress`). The v1.37.0
image ships no dbus while its containerd sets `SystemdCgroup = true`.

**Using k3d instead**, which the guide allows ("Any other local cluster works if kind is
unavailable - record which one"):

```
k3d cluster create mayday --image rancher/k3s:v1.37.3-k3s1 --wait
```

k3s v1.37.3+k3s1, single server node `k3d-mayday-server-0`, matches kubectl v1.37.3.

## Decisions

- `crd:allowDangerousTypes=true` in the `manifests` Makefile target: Section 4 defines
  `velocityBytesPerSec` and `tteSeconds` as `float64`; controller-gen refuses floats without
  this flag.
- Run builds and tests with `CGO_ENABLED=0`, and link manager binaries with
  `-ldflags=-linkmode=internal`. With the external linker the process stalls in `D` state on
  this host under memory pressure; the project needs no cgo, and internal linking finishes
  in seconds.

## Facts verified on the cluster (step 2)

- Summary API path: `/api/v1/nodes/<node>/stats/summary` returns **404** on k3s v1.37.3.
  The working path is `/api/v1/nodes/<node>/proxy/stats/summary`, so the RBAC resource is
  `nodes/proxy` (get), not `nodes/stats`. Section 5.3's marker is wrong for this cluster.
- Pod readings carry `ephemeral-storage.usedBytes`; the `availableBytes` / `capacityBytes`
  in that block are **node filesystem** numbers, not the Pod limit. The Pod limit must come
  from `spec.containers[].resources.limits.ephemeral-storage`.
- Containers have **no** `ephemeral-storage` key: attribution is `rootfs.usedBytes` +
  `logs.usedBytes`. Volumes (including `emptyDir`) report `usedBytes`.
- Events: the controller uses controller-runtime's `GetEventRecorder` (events.k8s.io/v1),
  because `GetEventRecorderFor` (core/v1) is deprecated and staticcheck flags it. RBAC is
  therefore `events.k8s.io/events`, not core `events`.

## Live check (step 4)

A scratch-image filler wrote 20 MiB every 2s (1Gi limit, 5s poll) on the rebuilt k3d cluster.
The controller moved the Policy `Normal -> Notice` at 60 MiB / TTE 96s, then
`Notice -> Critical` at 140 MiB / TTE 55s, emitting `PhaseChanged` events. It skipped
`Warning` because the 5s poll and the burst moved TTE from 96s to 55s across the 70-80s band;
that is Algorithm A latest-pair noise, not a state-machine fault. Velocity alternated between
0 and ~20 MiB/s for the same reason, and the phase correctly held Critical while TTE was
unknown.

## Pause / resume (step 5)

- The controller calls the Section 11 contract at `http://<podIP>:<port><basePath>/pause`
  and `/resume` with a 5s client timeout. It acts on the worst Pod only, and only on a
  phase transition: pause at Warning or worse, stay paused through Notice, resume at Normal.
  Recovery keeps the pause. A failed call emits `PauseFailed`/`ResumeFailed` and is **not**
  retried until the next phase transition; an app can keep filling after a transient
  failure. Retry and per-Pod action tracking belong with the incident lifecycle in steps 6-8.
- The manager must run **in-cluster** for pause/resume: a manager on the host cannot route to
  k3d Pod IPs, so the call times out. Live checks use the manager Deployment from
  `config/default` with a scratch image and an `emptyDir` at `/tmp` for the generated TLS certs.
- `examples/pillow-app` implements the contract: `/readyz` returns 503 while draining,
  `/healthz` stays 200 so kubelet never restarts a paused Pod and loses the state MAYDAY is
  protecting. `examples/pillow-app/deployment.yaml` wires the probes (`periodSeconds: 2`,
  `failureThreshold: 1`) and an `emptyDir` under the 1Gi limit.
- Ingress guardrail: lower the Service/ingress rate limit during a pause, never zero it.
  Zeroing turns a pause into an outage and guarantees a retry flood on resume. Readiness
  propagation (EndpointSlice, kube-proxy, ingress) is measured on the cluster, not assumed.

## Live check (step 5)

Ran the manager as an in-cluster Pod against `examples/pillow-app` (1Gi limit, 5s poll,
20 MiB every 2s). The phase went `Normal -> Critical` at 629 MiB with TTE 125s (the pair was
short and noisy), the controller called `/mayday/pause`, and the app logged the incident.
The Pod stayed `Running` with 0 restarts while `/readyz` returned 503 and `/healthz` 200, and
usage stopped at 650,178,560 bytes after the one in-flight 20 MiB write. That is the step's
done-when: the Pod stops filling and stays alive.

The first attempt ran the manager on the host and the pause timed out: host networking cannot
reach k3d Pod IPs. The in-cluster run is the faithful path.

## Checkpoint (step 6)

- The controller calls `POST /mayday/checkpoint` at Warning or Critical, after the
  pause. The app returns immediately with a replayable state
  (`pending|creating|uploading|verifying|done|failed`) and the controller polls on
  the normal reconcile; no request is held open.
- `internal/checkpoint` applies Section 9.2 and reports a level:
  `transport -> metadata -> checksum -> readback -> restore`. A report for another
  generation or workload is rejected. Deletion will require `restore`.
- The example app streams a tar of its data directory straight into an S3
  multipart upload (no second copy on disk), uploads a manifest object, then
  downloads the object back, re-hashes it, and walks it as a restore dry-run.
  `MAYDAY_POD_UID` comes from the Downward API, so a replacement Pod cannot claim
  an older checkpoint.
- The development backend is SeaweedFS (`chrislusf/seaweedfs`) in-cluster, because
  the MinIO images were not pullable on this host. The code path is one S3 client;
  production still targets Rook Ceph RGW (Section 9.1).

## Live check (step 6)

`Normal -> Critical` at 838 MiB, generation 1 checkpoint uploaded and verified at
level `restore`, size 838,882,304 bytes. Upload plus read-back took about 50 s.

Benchmark 2 drives the same create + upload + read-back path directly from the
app (`-prefill` fills an exact size before the fill loop, then a manual pause and
`POST /mayday/checkpoint` starts generation 1). Wall-clock, three runs on k3d
against SeaweedFS:

| Checkpoint size | Time | Effective throughput |
|---|---|---|
| 100 MiB (104,861,184 B) | 1.04 s | ~101 MiB/s |
| 500 MiB (524,301,824 B) | 5.11 s | ~103 MiB/s |
| 1 GiB (1,073,769,472 B) | 9.16 s | ~117 MiB/s |

Each run includes SHA-256 creation, multipart upload, stat, full read-back and
re-hash. Time grows linearly with size, about 8.9 ms/MiB, so `T_upload` can be
estimated from measured throughput rather than a fixed constant.

Two bugs surfaced only on the cluster: the CRD had to be re-applied before the new
status fields would persist (the API server silently drops unknown fields), and
`worstPod` kept choosing a dead Pod's last sample. `worstPod` now ignores samples
older than three poll intervals, so a replaced Pod cannot keep status and actions
pointed at a dead IP.

## Status per build step

| Step | State |
|---|---|
| 0. Tool check | done |
| 1. Scaffold + CRD types | done |
| 2. v1 watch and log | done: selector-matched Pods from cache, per-node Summary poll at the Policy interval, bounded history keyed by Pod UID, worst Pod in status, events + logs for per-Pod detail |
| 3. Prediction (algorithm A) | done: `internal/predict` computes the latest-pair slope and TTE; status carries velocity, TTE, quality, sample count, measurement time and window. A synthetic replay test passes; real trace scoring waits for algorithms B-E at step 10. |
| 4. State machine + warning levels | done: `predict.NextLevel` applies the Section 6 warning rule (`TTE <= T_required + margin`) with immediate escalation and 1.5x / 3x hysteresis on de-escalation; `status.phase` is published and events fire only on transitions. A live filler on k3d reached Notice then Critical. Only the Pod-limit risk path is wired; node pressure and the action cooldowns wait for Sections 5.2 and 8-10. Phase timings in `warningConfig` are placeholders until steps 5-7 measure them. |
| 5. Pause / resume | done: the controller calls the app contract on phase transitions (pause at Warning or worse, resume at Normal, Recovery stays paused); `examples/pillow-app` implements pause/resume with the readiness split and a burst writer. Live check on k3d: the Pod stopped filling, stayed Running with 0 restarts, `/readyz` 503, `/healthz` 200. |

