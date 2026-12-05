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

## Status per build step

| Step | State |
|---|---|
| 0. Tool check | done |
| 1. Scaffold + CRD types | done |
| 2. v1 watch and log | done: selector-matched Pods from cache, per-node Summary poll at the Policy interval, bounded history keyed by Pod UID, worst Pod in status, events + logs for per-Pod detail |
| 3. Prediction (algorithm A) | done: `internal/predict` computes the latest-pair slope and TTE; status carries velocity, TTE, quality, sample count, measurement time and window. A synthetic replay test passes; real trace scoring waits for algorithms B-E at step 10. |
| 4. State machine + warning levels | done: `predict.NextLevel` applies the Section 6 warning rule (`TTE <= T_required + margin`) with immediate escalation and 1.5x / 3x hysteresis on de-escalation; `status.phase` is published and events fire only on transitions. A live filler on k3d reached Notice then Critical. Only the Pod-limit risk path is wired; node pressure and the action cooldowns wait for Sections 5.2 and 8-10. Phase timings in `warningConfig` are placeholders until steps 5-7 measure them. |

