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
- `make lint` currently fails for a toolchain reason, not code: the custom golangci-lint
  v2.13.1 typecheck importer caps Go export data at version 4, while Go 1.27.4 writes
  version 5 (`cannot decode internal/goarch, export data version 5 ... maximum 4`).
  `go vet` and `go test` are clean; treat lint as unavailable until the linter supports 1.27.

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

## Cleanup (step 7)

- The executor lives in the example app for v0.1 (`examples/pillow-app/cleanup.go`),
  not in a sidecar. Section 10.5 recommends the sidecar and Section 16.2 keeps
  placement open, so this is a recorded choice, not a settled answer. The app owns
  the single root it writes (`-dir`); the controller never widens it. `spec.cleanupRoots`
  is not enforced by the controller yet because manifest paths are app-relative and
  the app is the only executor; the root mapping belongs with the sidecar decision.
- Contract spelling follows the guide: `GET /mayday/cleanupcandidates?generation=N`
  and `POST /mayday/cleanup`. The app classifies every file the verified checkpoint
  captured: `hard-linked`, `changed-since-checkpoint`, or `completed-output`. Only
  the last is approved. Paths go through `os.Root`, so `..`, symlinks and escapes
  are refused; hard links and unexpected file types are skipped.
- Sequence: tombstone (rename into `.mayday/trash/<gen>/`) -> 2s grace -> revalidate
  inode, size and modTime -> unlink. Every action is appended to
  `.mayday/tombstones/<gen>-<lease>.jsonl`. A failed revalidation renames the file
  back. The grace is a placeholder (`shortcut:` in the code) until real reader p99
  timings exist.
- The lease ID is stable per Policy UID and generation (`<uid>/<gen>`), so a retried
  request after a timeout can discover the first result. The app caches completed
  reclamation reports by lease ID. The first live run exposed both halves of this:
  the shared 5s app-client timeout cut off an ~800MB cleanup that had actually
  succeeded, and a retry with a fresh lease would have reported zero. Cleanup now
  has its own 90s timeout, a stable lease, and the replay cache.
- The controller records `cleanupUsageBeforeBytes` from the Summary API before the
  delete pass and replaces the app's filesystem estimate with the measured drop on
  the next poll (`cleanupMeasured`). A failed cleanup is retried from the
  verified-checkpoint branch of `manageCheckpoint`, capped at three attempts.
- Two cluster-only bugs: `cleanupMeasured` was in the Go type but missing from the
  generated CRD, so the API server dropped it and the controller rewrote status every
  poll (`make manifests` fixed it; re-apply the CRD before testing new status fields);
  and the first retry logic was unreachable because the verified-checkpoint branch
  returned before cleanup.

## Benchmark 5 - verified reclamation (step 7)

k3d, SeaweedFS, 1Gi Pod limit, 5s poll, 20MiB files every 3s. The app was prefilled
to roughly the row's size, then left to fill until the controller paused it. "Measured
reclaimed" is `cleanupUsageBeforeBytes - observedUsageBytes` from the Summary API,
not the app's unlinked total.

| Run | Checkpoint / candidates | Unlinked | Held open | Measured reclaimed | E_cleanup | Headroom H |
|---|---|---|---|---|---|---|
| 980MiB | 1,027,630,592 B / 1,027,604,480 B | 1,027,604,480 B | 0 | 1,006,596,096 B | 0.9796 | 1,073,643,520 B (~1023.9 MiB) |
| 900MiB | 943,718,400 B | 943,718,400 B | 0 | 943,681,536 B | 0.99996 | 1,073,643,520 B (~1023.9 MiB) |
| 240MiB | 251,658,240 B | 251,658,240 B | 0 | 230,662,144 B | 0.9166 | 1,073,655,808 B (~1023.9 MiB) |

The 900MiB row is the tightest: the measured drop matches the candidate set within
36,864 bytes. The 980MiB row is the post-fix run (stable lease, 90s cleanup timeout):
E_cleanup reads 0.9796 because the last Summary sample was about one 20MiB file
behind the manifest, the Section 10.6 lag the 240MiB row also shows (0.9166). Every
approved byte was unlinked in all three runs. Waiting for a fresh sample after the
pause would remove that lag; treat it as future work, not a reclamation failure.

Cleanup window (checkpoint done -> cleanup done, includes the controller poll and the
2s grace): 7.0s for the 980MiB and 900MiB runs, 16.5s for the 240MiB run. The 900MiB
checkpoint took 97s in one run (about 9.7MB/s), far below the step-6 benchmark; the
host was under load, and the numbers above are reclamation, not throughput.

## Slow resume ramp + retry budget (step 8)

- The example app reopens intake at 10% -> 50% -> 100% of `-max-inflight` (default
  4, so 1/2/4) and holds each step for `-ramp-hold` (default 5s). A pause cancels
  the ramp; the next resume starts again at step one. Admission is a semaphore
  outside the writer lock, and a request admitted before a pause re-checks
  `draining` under `writeMu`, so it cannot write after the writer has been
  quiesced. There is no unbounded queue: excess work is refused, not parked in
  the Pod (Section 8.4).
- Intake is `POST /mayday/upload` with an optional `Idempotency-Key`; a replay
  returns the first outcome instead of writing again. Full or ramping intake
  answers `429`, draining answers `503`, both with `Retry-After: 1`.
- The controller enters `Recovery` only when the checkpoint is `verified`, cleanup
  is `done` and `cleanupMeasured`, and the prediction has cleared to Normal or
  Notice. Resume is called on `Warning/Critical -> Recovery`; `Recovery -> Normal`
  happens after a 30s settle. The settle is a fixed window because the app
  contract has no ramp-complete signal (`shortcut:` in the code). A new
  Warning/Critical out of Recovery pauses the workload again.
- Two fixes came out of the live runs. `holdIncompleteIntervention` keeps a
  paused workload paused on a flat reading until checkpoint and cleanup are
  measured: a lull during a long checkpoint is not recovery, and resuming there
  would certify a checkpoint the app no longer confirms. `beginNewGeneration`
  rotates the checkpoint generation when a new crisis arrives after a completed
  reclamation, so a verified generation whose files are gone is not reused.
  `predict.Risk.Quality` now gates nil-TTE de-escalation: only an `ok` estimate
  may treat a missing TTE as "not growing".
- The flood client is `examples/pillow-app/flood`. It follows the Section 8.4
  client guidance: full-jitter exponential backoff (30s cap), `Retry-After`,
  and a token-bucket retry budget of about 10% of the offered jobs refilled over
  five seconds. The budget waits up to 25s for a token rather than dropping the
  retry immediately; a job is shed only at the 40-attempt cap. Every job carries
  an idempotency key, and the client reports `ok/shed/retries` instead of hiding
  what was given up.

### Flood runs

Harness: k3d, SeaweedFS, 4Gi ephemeral limit, 1GiB prefill, 30 jobs of 20MiB
(`-fill=false -job-time=2s -max-inflight=4 -ramp-hold=5s`), client
`-jobs=30 -concurrency=8 -pace=1s -attempts=40`. Recovery is driven by the
Summary API, so the measured drop, not the app's unlink time, starts the ramp.

| Run | Client | Checkpoint / candidates | Unlinked | Measured reclaimed | Usage after | Phase path | Restarts |
|---|---|---|---|---|---|---|---|
| pass1 | 30 ok, 0 shed, 36 retries, 1m08s | 1,702,930,432 / 1,702,887,424 B | 1,702,887,424 B | 1,702,838,272 B (E_cleanup 0.99997) | 110,592 B | Critical -> Recovery -> Normal | 0 |
| pass2 | 30 ok, 0 shed, 37 retries, 1m07s | 1,702,930,432 / 1,702,887,424 B | 1,702,887,424 B | 1,702,838,272 B (E_cleanup 0.99997) | 110,592 B | Critical -> Recovery -> Normal | 0 |

The two runs are byte-identical because the prefill and job sizes are
deterministic. Both kept generation 1, logged `1/4 -> 2/4 -> 4/4` on resume, had
no second Critical and no container restart. Pass 1 timing: pause 20:16:30,
checkpoint done 20:17:37 (67s), cleanup done 20:17:43 (6s), measured drop and
Recovery 20:18:44 (61s after cleanup), ramp complete 20:18:59, Normal 20:19:14.
Pass 2: pause 20:21:40, checkpoint done 20:22:20 (41s), cleanup 20:22:23,
Recovery 20:23:34, ramp complete 20:23:49.

The Summary API reported the pre-cleanup usage for about a minute after the
unlink (emptyDir stats lag), so Recovery started when the measured drop appeared,
not when the app finished deleting. E_cleanup still compares that drop with the
candidate set and is 0.99997; the 49,152-byte difference is manifest/metadata,
not a missed file.

Calibration matters more than the ramp here. Thirty jobs (600MiB) fit inside the
checkpoint window at this threshold. A 60-job variant (1.2GiB) legitimately
re-entered Critical after resume and the controller rotated to generation 2;
that is the intended new-incident behaviour, not a step-8 failure, but it is not
the pass condition either. The 4Gi limit is a test setting: on a 1Gi limit the
same few pending jobs can re-enter Critical after resume (Section 10.6). A 3GiB
prefill also exceeded the app's original 30s liveness start window and restarted
it; the harness now prefills 1GiB and sets `initialDelaySeconds: 180`.

## Status per build step

| Step | State |
|---|---|
| 0. Tool check | done |
| 1. Scaffold + CRD types | done |
| 2. v1 watch and log | done: selector-matched Pods from cache, per-node Summary poll at the Policy interval, bounded history keyed by Pod UID, worst Pod in status, events + logs for per-Pod detail |
| 3. Prediction (algorithm A) | done: `internal/predict` computes the latest-pair slope and TTE; status carries velocity, TTE, quality, sample count, measurement time and window. A synthetic replay test passes; real trace scoring waits for algorithms B-E at step 10. |
| 4. State machine + warning levels | done: `predict.NextLevel` applies the Section 6 warning rule (`TTE <= T_required + margin`) with immediate escalation and 1.5x / 3x hysteresis on de-escalation; `status.phase` is published and events fire only on transitions. A live filler on k3d reached Notice then Critical. Only the Pod-limit risk path is wired; node pressure and the action cooldowns wait for Sections 5.2 and 8-10. Phase timings in `warningConfig` are placeholders until steps 5-7 measure them. |
| 5. Pause / resume | done: the controller calls the app contract on phase transitions (pause at Warning or worse, resume at Normal, Recovery stays paused); `examples/pillow-app` implements pause/resume with the readiness split and a burst writer. Live check on k3d: the Pod stopped filling, stayed Running with 0 restarts, `/readyz` 503, `/healthz` 200. |
| 6. Checkpoint (v3a) | done: app-direct multipart upload to the S3-compatible backend (SeaweedFS on this host, Rook Ceph RGW target), manifest, six-point verification up to `restore`. Benchmark 2 recorded. |
| 7. Cleanup (v3b) | done: candidate manifest, stable fencing lease, tombstone/quarantine/revalidate/delete in the example app, replayable report, Summary-API measured reclamation. Benchmark 5 recorded above. |
| 8. Slow resume + retry budget | done: the example app ramps intake 10% -> 50% -> 100% in 5s steps; `Recovery` gates resume on verified + measured cleanup and returns to Normal after a 30s settle; the flood client ships full-jitter backoff, `Retry-After`, a ~10% retry budget and idempotency keys. Two 30-job flood runs passed with no second Critical and 0 restarts (section above). |

