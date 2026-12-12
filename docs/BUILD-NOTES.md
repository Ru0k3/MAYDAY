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
  is enforced twice: the manifest now reports the app's base directory
  (`baseDir`), so the controller resolves each candidate against it and refuses
  anything outside the roots before approving (gap 1, Dec 10); the app still
  re-checks against its own directory before tombstoning, using the same rule
  (`appclient.CandidateUnderRoots`). A manifest without an absolute base
  directory keeps the old behaviour — the roots ride along and only the app
  enforces them. An app that lies about its base directory or its paths is
  still not bounded by the controller; only a sidecar with filesystem access
  could bound that, and that stays with the sidecar decision.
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

### Warning budget timing (step 7)

The kubelet publishes `ephemeral-storage.usedBytes` in ~90s steps, so at the step 7
fill rate (20MiB every 3s) the 5s poll jumps from the last pre-refresh reading past
the 10s-wide Warning band straight to Critical. The three measured runs therefore
kept the same 1Gi limit and 5s poll, prefilled 580MiB, waited until the Summary API
showed the prefill, and then sent one 36MiB upload (`-fill=false`) so a single 36MiB
step landed inside the Warning band. The upload uses the same writer path as the
filler.

| Run | Phase path | Checkpoint | Pause = Paused - PhaseChanged | Cleanup = CleanupCompleted - CheckpointVerified |
|---|---|---|---|---|
| 1 | Normal -> Warning | 645,933,056 B | 0.87 ms | 2.055 s |
| 2 | Normal -> Warning | 645,933,056 B | 0.67 ms | 2.050 s |
| 3 | Normal -> Warning | 645,933,056 B | 0.72 ms | 2.057 s |

All three runs had one event per reason, no manager restart and no duplicate event
series. The slowest values are 0.87ms pause and 2.057s cleanup; `warningConfig`
budgets them at 1ms and 3s. An earlier 1GiB Critical pilot measured 0.93ms and
2.067s, so the cleanup budget is not sensitive to the 616MiB-to-1GiB size range.
Cleanup floors near 2s because the app waits its 2s tombstone grace before the
delete pass.

The controller writes `events.k8s.io/v1` events, so `lastTimestamp` is empty and
`kubectl get events --sort-by=.lastTimestamp` does not order them; the gaps above
come from `eventTime`. One earlier run hit a node-wide API stall: the manager lost
leader election and exited, and the restarted manager's duplicate cleanup call read
the app's replay cache (0.66ms). That run is excluded; it is why the benchmark
manager ran with leader election off.

### Cleanup safety floor (decision, 10 Dec 2026)

The open question was whether to raise the Cleanup budget in
`warningConfig` from the measured 3s to an 8s "safety floor" for the
node-wide API stall. The answer is no — Cleanup stays 3s.

- **The 8s figure has no provenance.** No 8s duration exists anywhere in
  the repo, the docs, or the git history. The stall event is real
  (above): the manager lost leader election and exited. What was
  measured in that run is the restarted manager's duplicate cleanup
  call reading the app's replay cache in 0.66ms — and the stall's own
  duration was never recorded. The "8s cleanup outlier" was an earlier
  assistant's claim, not a measurement.
- **The stall was not a cleanup duration.** It was a node-wide API
  event: the manager could not reach the API server at all, lost
  leader election, and exited. It could equally have hit pause,
  checkpoint, verify, or the Summary fetch. Attributing it to Cleanup
  would imply cleanup itself takes 8s, which nothing measured.
- **Cleanup is a planning number only.** `warningConfig` is used in
  exactly one place (controller line 357, via `ForSize`) for the level
  math: it sizes the bands through `Required.Total()`. It is not a
  timeout anywhere. The cleanup call itself is bounded by the 90s
  `cleanupTimeout` in `internal/appclient` (tombstone grace plus the
  delete pass, with the 2-minute lease and replay on timeout), so a
  slow cleanup is already handled operationally.
- **Stall risk lives in Buffer.** `Buffer` (10s) is the `Required`
  split for unmodeled delays in the intervention window — API latency,
  poll gaps, scheduling — plus the 10s decision margin, so the Warning
  band already carries 20s of slack above the measured phases. A
  manager exit on leader-election loss is a liveness issue, not a
  budget issue: no budget value keeps a dead manager working.
- **What raising it would cost.** Cleanup 3s → 8s shifts every band
  +5s: required 37.1146s → 42.1146s, Warning 47.1146s → 52.1146s,
  Critical 37.1146s → 42.1146s, Notice 94.2292s → 104.2292s. Two
  dead-reckoning replay tests pin the current lines (reading TTE 100s
  and 102s asserted Normal) and would fail, and the live-check recipe
  (prefill 70 MiB, tuned to the 907.5–943.9 MiB window the 47.11s /
  94.23s lines produce) would need re-tuning and a live re-validation
  — all to budget for a number that was never measured.
- **Revisit rule.** If a future stall is measured with a duration,
  record the duration and which phase it hit. If it hit cleanup work
  (not the API layer), resize Cleanup from that measurement; if it hit
  the API layer, it belongs in Buffer.

`TestShippedCleanupBudget` pins Cleanup at 3s and the 37.1146s /
47.1146s / 94.2292s bands for a 1 GiB threshold, so a future change
cannot move them silently.

### Tombstone + Horizon deletion, finished (decision, 10 Dec 2026)

The Section 10 deletion design was proposed on 2 Dec 2026 and built in
step 7, but three of its pieces were placeholders. Audited 10 Dec 2026
against the design (build guide Section 10) before building:

- **Already there:** tombstone (rename to `.mayday/trash/<gen>/` on the
  same filesystem, audit log in `.mayday/tombstones/<gen>-<lease>.jsonl`);
  quarantine (the trash is the quarantine; restore is a rename back);
  the lease as a fencing token (stable `<uid>/<gen>`, 2 min, expiry
  checked, replay cache by lease ID); the manifest (only
  checkpoint-linked, unchanged, non-hard-linked files approved);
  filesystem-safe execution (`os.Root`, regular-file and nlink checks,
  cleanup roots); reclamation verified through the Summary API
  (`verifyReclamation`, Benchmark 5: E_cleanup 0.9166–0.99996).
- **Missing, now built:**
  - **Grace from measured p99s.** Was a fixed 2s, flagged `shortcut:`
    in the code. The app now records how long each file is held open
    (checkpoint reads in `writeTar`, image writes in `writeSized`),
    keeps the last 256 durations, and derives the grace at cleanup
    time: p99 + 1s buffer for estimation error, the tail beyond p99,
    and scheduling jitter. Replica lag and clock skew are zero here
    (one copy on one host, durations on the monotonic clock). With
    fewer than 10 samples the configured `-cleanup-grace` (2s) is the
    fallback; the result is capped at 30s so the grace plus the delete
    pass always fits the 90s cleanup timeout. The derived grace is
    logged per cleanup.
  - **Last-second revalidation: generation + open handles.** The
    delete pass already checked the lease and the trash inode. It now
    also re-checks that the checkpoint for the file's generation is
    still the verified one, and that no file descriptor in the app
    still holds the trash path (`/proc/self/fd`); a held-open file is
    restored, not deleted. Anything uncertain is restored.
  - **Abort un-tombstones.** A lease expiring mid-cleanup used to
    `break` and strand the remaining files in trash forever (the
    manifest skips `.mayday/` paths, so no later cleanup revisits
    them). It now restores everything still waiting.
  - **Accurate audit labels.** A revalidation failure used to record
    "restored" even when no rename happened. The log now says
    "trash-lost" (entry gone), "trash-changed" (a different file at
    the trash path, left alone), "restored-held-open", or "restored"
    only when the rename really happened. A failed tombstone rename
    is "tombstone-failed", not "tombstoned".
  - **Zero-reclamation liveness.** `verifyReclamation` only marked a
    cleanup measured when the Summary API showed a drop. A cleanup
    that reclaimed zero bytes (empty candidate set, or everything
    held open) therefore never became measured — and Recovery and the
    next generation both need `CleanupMeasured`, so the Pod stayed
    paused forever. A zero report is now accepted as measured at zero;
    a positive report still waits for the Summary drop (the sample is
    just stale, it steps ~90s).
- **Deliberately not built:** generation-bump on reactivation — the
  race it defeats cannot happen here (the rename removes the path,
  and `writeMu` quiesces all readers and writers during cleanup); the
  open-handle check covers the residual case. Refcount tracking — the
  open-handle check is the runtime equivalent for this app. Sidecar
  placement / dedicated identity (Section 10.5 PROPOSED) — v0.1 does
  cleanup in the app, by design. Mount-boundary enforcement —
  `os.OpenRoot` confines to the root; crossing a mount inside the root
  is not enforced (the app dir is an emptyDir, one mount in practice).
  E_cleanup as a status field — it is derivable from the four reported
  numbers; CRD churn is not justified.

New tests: `TestP99Hold`, `TestDerivedGraceFromMeasuredHolds`,
`TestCleanupRestoresHeldOpenFile`, `TestCleanupRestoresOnLeaseExpiry`,
`TestDeleteOneRestoresSupersededGeneration`,
`TestDeleteOneLeavesChangedTrashAlone` (pillow-app),
`TestVerifyReclamationAcceptsZeroReport` (controller). Controller
coverage 88.7% → 89.1%; predict 93.6% unchanged.

### Live validation of the deletion change (InstaBox, 10 Dec 2026, manager v21)

One run, same recipe as the v6 live checks (pillow-app, 1 GiB limit,
5s poll, prefill 70 MiB, fill 0.85 MiB/s, policy only after the
prefill was in the first sample). Manager v21 + pillow-app
`deletion1` rebuilt from the f338a3b tree. All success criteria met.

- **Derived grace, live:** app log `grace=1.075060054s (p99
  hold=75.060054ms, samples=256)` — p99 + 1s, not the old fixed 2s.
- **Warning poll 17:31:47Z:** reading 1,004,044,288 B (957.5 MiB),
  velocity 884,884 B/s (0.844 MB/s, step rate), age 35.29s,
  projected TTE 43.48s. The estimator fired on projection alone (the
  reading sat unchanged for 35s while projected TTE fell 78.61s →
  43.48s). The reading-alone TTE was 78.77s — Notice, not Normal: the
  triggering step (+98.2 MiB) landed above the 907.5–943.9 MiB
  window, the same sensitivity case as laptop run 2. The estimator
  and the bands are unchanged by this change, so this is the known
  recipe sensitivity, not a regression.
- **Four-number report:** candidates 1,034,210,401, unlinked
  1,034,210,401, heldOpen 0, reclaimed (app estimate)
  1,034,210,401. **Measured reclamation:** 1,004,044,288 −
  327,680 = 1,003,716,608, `CleanupMeasured=true` — the app's
  estimate was replaced by the Summary drop, as designed.
  E_cleanup ≈ 0.9705 (the gap is the known Summary lag: the manifest
  is the app's filesystem view, the reading lags it by up to a
  sensor step).
- **Tombstone audit:** 1,162 lines = 581 `tombstoned` + 581
  `deleted`, zero `restored`, `restored-held-open`, `trash-lost`,
  `trash-changed`, `aborted-lease-expired`. Tombstone→delete gap
  ~1.12s, consistent with the 1.075s grace.
- **Phase path:** Normal → Notice (5s) → Normal → Notice →
  Warning (17:31:47, pause) → Critical (17:31:54) → Recovery
  (17:32:35, resume) → Normal (17:33:07). Checkpoint gen 1
  verified at `restore`, 1,034,628,096 B. Write rate ~1 per 5s poll.
  No errors in manager or app logs.
- **Minor observations, not failures:** `tteSeconds` was null for
  two polls just before the triggering step (cause not established,
  self-recovered at the fresh step); a transient post-recovery
  Notice 17:34:22–27Z as the sensor caught the resumed fill, back
  to Normal in 5s.

### Dead reckoning on the 90s sensor (fix/dead-reckoning)

The stale limit was three missed polls (`3 * interval`, 33s at an 11s poll),
but the sensor's *value* refreshes only about every 90s, so the TTE was
computed from a value up to 90s old and the level lagged the real fill by
up to ~90s. Correction to the v1 premise (v2, 9 Dec 2026): the kubelet
fs-stats *timestamp* advances on every fetch — it is fresh. What lags
~90s is the `usedBytes` value, which steps every ~80-160s. The staleness
lives in the value, not the timestamp. Two controller-side changes, no Pod
overhead (no new Pod calls, no sidecar, no app-contract change):

- Dead reckoning (`internal/predict`): `Result.ProjectedUsageBytes` carries
  the last reading forward to now at the measured velocity
  (`last + velocity * age`, only when growing and the reading is not from
  the future). `withTTE` and the `Risk.UsageBytes` in `publishWorst` use
  the projected value; `status.ObservedUsageBytes` still reports the last
  reading, because the projection is a decision input, not a measurement.
- Stale limit matched to the sensor (`internal/controller`):
  `sensorRefreshSeconds = 90`, and the `Estimate` call passes
  `maxAge = sensorRefresh + 2 * interval` (~112s at an 11s poll). `worstPod`
  keeps `3 * interval`: it checks `Fetched` (controller time, advances
  every poll), so the 90s kubelet lag does not apply there.

Known limits: this narrows the blind spot in the *decision*, not in the
*sensor* — the reading still jumps every ~90s, and the projection is an
estimate. If the Pod's real fill rate spikes between readings, the
projection underestimates; the burst check and the next refresh correct it,
but there is no guarantee for a Pod that fills in under ~90s. The 90s
refresh is measured on k3d/k3s: if the cluster changes, re-measure the
`usedBytes` value steps and update `sensorRefreshSeconds`.

Live re-run (laptop cluster, 8 Dec 2026, v1 patch at `173877e`): steps 1-5
green — gofmt clean, `go vet` 0, `make test` exit 0 (controller 88.2%,
predict 94.8%), diff exactly the 6 expected files, 304 insertions / 10
deletions. Step 6: the literal 580MiB prefill + 36MiB upload reproduced the
burst failure — Normal -> Critical at 18:12:05 (usedBytes 608,186,368,
velocity 121,635,635 B/s, TTE 3.15s) because the whole prefill appeared in
one poll. With a tuned 540MiB prefill + one 44MiB step: Normal -> Notice at
18:31:15.531, Notice -> Warning at 18:31:20.331 (`eventTime`), Paused at
18:31:20.332; reading 612,442,112 B, velocity 9,227,468.8 B/s, reading TTE
50.0s against a 47.11s warning line, projection crosses 47.11s at age
~2.9s. Warning fired on the projection, as designed — but the run also
exposed the two v2 defects below.

### Dead reckoning v2 (fix/dead-reckoning, on top of v1)

Two defects found on the laptop live run, both fixed here:

- **Status hot loop (real bug).** The projected TTE depends on wall-clock
  `now`, so `status.TimeToEvictionSeconds` differed on every reconcile.
  v1's `publishWorst` wrote status on any estimate change, so the write
  triggered a watch event, which reconciled again and wrote again: 59
  status writes in one second, 288 in ~9s, plus etcd "database is locked"
  errors. v2 writes status only when a new sample arrived, the level
  changed, or the worst Pod changed — never merely because the projected
  TTE ticked. The level decision still uses the projected TTE on every
  tick, so a projection-driven level change between polls is still written
  (the level-change condition covers it). Action state (checkpoint /
  cleanup progress) no longer opens the write gate either: it is
  re-derived on the next poll, and a failing checkpoint increments its
  attempt counter every tick, which would reintroduce the loop. Three new
  envtest specs pin the gate: no rewrite on a ticking TTE with no new
  sample, a write on a new sample, a write on a level change with no new
  sample. The no-rewrite spec needs a 10 MiB/s velocity to discriminate:
  at 10 B/s the projection moves 0.05 bytes in 5ms, which truncates away
  in the int64 projected value, so v1 passed it too. Seed times are
  truncated to seconds, as the real sensor is: the kubelet timestamp is a
  `metav1.Time`, so a status round trip preserves it exactly, and
  nanosecond seed times would fake a new sample on every reconcile. One
  refinement from review: a pause/resume confirmation also opens the
  gate. `act()` decides from the persisted Paused flag, so a pause that
  succeeds on a no-sample tick would be discarded and re-issued on the
  next poll — and a duplicate resume restarts the app's ramp
  (`startRamp` resets it to 10%). The confirmation only changes when
  wantPaused flips, so once persisted the next tick makes no call and it
  cannot loop. Checkpoint/cleanup progress still does not open the gate.
  A fourth spec pins it with a flaky app (first pause fails, then
  succeeds): the confirmation is persisted on the no-sample tick and the
  app is not called again on the next poll.
- **Wrong age premise.** v1 measured the projection age from the fetch
  timestamp (`now - last.Time`), assuming it is up to 90s old. Raw probes
  show the timestamp advances on every fetch while the *value* lags ~90s,
  so that age was 0-5s and the projection bought about one poll interval.
  v2 measures the age from when the value last changed
  (`lastValueChangeTime`, the most recent sample whose `usedBytes`
  differs from its predecessor), capped at `sensorRefreshSeconds` (90s).
  Right after a jump the value is fresh (age ~0); as it sits unchanged,
  the age grows to the cap and the projection grows with it. The 90s
  stale limit itself is unchanged — it matches the value lag. The
  `Estimate`/`EstimateWith`/`EstimateWithBurst` signatures take a
  `projectionCap` (cap <= 0 means no cap); `Result` gains
  `ProjectionAgeSeconds`, the capped age actually used. Tests build a
  value-change history (ramp-then-freeze), not just fetch times.

  Live re-run (laptop cluster, 9 Dec 2026, v2 patch at `7eab311`):
  the loop fix verified — exactly 1 status write per 5s poll, 33 writes
  across ~165s, zero etcd "database is locked" errors (v1 did 59 writes
  in one second). But Warning did not fire: Normal -> Notice at
  19:23:01, Notice -> Normal at 19:23:06. At the step poll the reading
  was 612,433,920 B with velocity 9,227,468.8 B/s, reading TTE 49.99s
  and projected TTE 49.69s against the 47.11s warning line (age 0.3s;
  the crossing needed 2.88s of age). One poll later the velocity
  collapsed to 1.65 MB/s and the projected TTE jumped to ~275s. The v1
  "Warning on projection" is therefore a loop artifact: rapid
  reconciles walked `now` ~2.9s past a fixed sample, inflating the age
  until the projection crossed. It does not evidence the 90s blind-spot
  fix. Root cause, not a tuning miss: the six-interval regression
  window is 30s at 5s poll, shorter than one sensor step (~90s), so a
  single jump is diluted across the window and then forgotten, and the
  burst check only covers the poll where the jump is the last interval.

### Dead reckoning v3 (fix/dead-reckoning, on top of v2)

The velocity now matches the sensor step. The shipped estimator takes
the max of the window slope (regression + burst check, as before) and
the step rate: the growth between the last two value changes divided
by the time between them, held constant until the next change arrives.
On step-shaped data that is the rate the value has actually been
moving at; on smooth data, where the value changes every poll, it is
the consecutive slope. With fewer than two value changes it is
undefined and the window slope stands alone, so a single step still
reports no Warning — the v2 live run's single-step outcome is
unchanged, and correctly so, since that Pod had stopped filling. The
step rate applies only in the shipped `Estimate` path; the trace
harness (`EstimateWith`, `EstimateWithBurst`) is unchanged, so the
Section 6.2 comparison still covers the five smoothing algorithms and
nothing in it was re-baselined. The shipped velocity is the comparison
winner plus the step rate, because the live sensor is step-shaped and
the traces are smooth 1s recordings — the two need different velocity
sources, and the docs say so here rather than pretending one number
covers both.

Why not lengthen the window to ~180s instead: the window is counted
in intervals, so spanning a fixed time needs time-based windowing at
both poll rates; it would break the pinned six-interval behavior
(`TestWindowIgnoresOlderHistory`: an old fast segment must not leak),
slow stop detection to the window length, and still read about half
the true rate between the first two jumps (one jump diluted across
180s). The step rate is one helper plus a max, and it reads the true
rate from the first pair of jumps.

Retention follows the estimator: `maxSamples` goes 20 -> 80, so two
value changes ~90s apart survive at the 5s poll (20 samples span
~100s, barely one step — the previous change had usually fallen out
and the step rate was undefined exactly when it was needed). At the
10s poll 80 samples is ~13 minutes, but only the newest window and
the last two changes are ever read, so the extra history is inert.
The stale check still bounds the hold: a held rate can drive a
projection only while the value is fresher than maxAge (90s + 2 polls
live); past that the estimate is stale and no projection is made.

Replay numbers (unit tests, not a live run): a sustained fill stepping
180 MiB every 90s at 2 MiB/s, 5s polls — at t=150s the reading is 824
MiB, reading TTE 100s (Normal), projected 944 MiB, projected TTE 40s
(Warning on projection, Normal on reading); the regression-only
velocity on the same samples is 0. `TestEstimateValueAge` now reads
the true 1 MiB/s ramp rate instead of the diluted 0.5 MiB/s regression
(90 MiB projected at now=90s, TTE 934s; capped at 120 MiB, TTE 904s).
`TestReplaySyntheticFill` holds 10 MiB/s through the flat tail (TTE
62.4/52.4/42.4s at i=4,5,6) and ends by staleness, not by the window
emptying. Live check still to do on the laptop: a sustained fill, not
a single step.

### Dead reckoning v4 (fix/dead-reckoning, on top of v3)

The v3 live run on InstaBox (9 Dec 2026, manager v17, sustained fill
2 MiB/s, 1 GiB limit, 5s poll) showed the projection works — in the
quiet phase the status TTE ticked down about 5s per poll as the value
age grew — but Warning was skipped: the sensor value held 25 MiB for
~74s, then jumped 155 MiB in one poll, and the phase went Normal ->
Critical. The v2 loop fix is confirmed again (exactly 1 status write
per poll). Run 1 (a prefill burst) was invalid as a fill, but it
validated the full pipeline end to end: pause, checkpoint verified at
restore, cleanup reclaimed, Recovery -> Normal.

Root cause: the velocity is max(window + burst, step), and the burst
path reads a sensor step as a burst. A step is a whole refresh of
growth arriving in one poll, so dividing the jump by one poll interval
reads a steady fill as a burst tens of times faster than it is — the
live run read 27.3 MB/s for a 2 MB/s fill, reading TTE collapsed to
32.5s against the 47.11s warning line, and the true step rate (2 MB/s)
lost to the max. A sensor step and a real burst look identical in one
sample; they differ only against history.

Fix: in the shipped `Estimate` path only, the burst check is skipped
when the newest jump is a sensor step. A jump is a sensor step when
all hold: the newest sample is a jump; at least three value changes
exist in retained history; the prior step rate — the rate between the
two changes before the newest one — is above zero; and the actual jump
is at most 2.0x the size that rate predicts over the time since the
previous change. Otherwise the burst stands: no history, a falling or
flat prior rate, or a jump far above the prediction all keep the burst
rate (safe default). The 2.0 tolerance matches the observed ~2x
variation in the sensor refresh itself (80-160s on k3d). The cost of
a jump wrongly treated as a step is bounded: the reading itself stays
truthful, only the look-ahead is dulled for one refresh, and the step
rate absorbs the jump at the next change. The trace harness is
unchanged — `EstimateWithBurst` keeps the unmodified burst check, so
the Section 6.2 comparison is still not re-baselined. The comparison
must use the prior rate, not the step rate including the latest jump:
that rate is defined as jump over time-since-last-change, so comparing
the jump against it would be vacuous.

Replay numbers (unit tests, not a live run): (a) a sustained fill at
1 MiB/s, stepping 90 MiB every 90s, 620 MiB prefill — at the t=270s
step poll the velocity is the regression slope 27/14 MiB/s (~1.93
MiB/s), TTE ~69.48s, Notice; the unmodified burst check on the same
samples reads 18 MiB/s, TTE ~7s, Critical. At t=360s, 90s after the
last change, the held step rate (1 MiB/s) projects 890 MiB to 980
MiB, TTE 44s, Warning on projection while the reading TTE (134s) is
still Normal. (b) A genuine burst on a 0.5 MiB/s fill, stepping 45
MiB every 90s, 100 MiB prefill, then a +295 MiB jump at t=360s (45
MiB steady plus a 250 MiB burst): the history predicts 45 MiB, so the
burst rate stands — velocity 59 MiB/s, TTE ~8.37s, Critical promptly.
The step rate alone would give TTE ~151s (Normal), so the Critical
comes from the burst check. A table test pins the rule itself: a jump
at the predicted size is a step, exactly 2x is still a step, just
above 2x is a burst; fewer than three changes, a falling prior rate,
or a flat latest sample all leave the burst standing. The sensor-step
replay fails on v3 code (gate reverted) and passes on v4; the burst
replay passes on both.

Live check (InstaBox, sustained fill): the first two jumps after fill
start have fewer than three changes, so the burst stands there — a
fast fill still goes Critical at jump 1 or 2, and the v3 rate (2
MiB/s) cannot be reused. The fill must be slow enough that the burst
TTE at jumps 1-2 stays above the 47.11s warning line: prefill 100
MiB at 0.85 MiB/s gives jump 1 TTE ~55.4s (Notice), jump 2 ~50.4s
(Notice), jump 3 onward suppressed by v4 (TTE ~424s, back to Normal),
and Warning on projection at used ~907.5 MiB, about 15.8 minutes in,
while the reading TTE is ~137s (Normal).

### Dead reckoning v5 (fix/dead-reckoning, on top of v4)

The v4 live run on InstaBox (9 Dec 2026, manager v18, sustained fill
0.85 MiB/s, 1 GiB limit, 5s poll, prefill 100 MiB) showed Warning
does fire — but on the burst, not the projection, so the criterion was
not met. First sample 130,105,344 B at 03:39:08Z (the policy was
applied after the app was Ready, so ~35s of fill was already in it).
Jump 1 at 03:40:34Z: 130 MiB -> 216 MiB (+85,721,088 B), burst
velocity 17.1 MB/s, TTE 49.77s, Notice, then Normal. Jump 2 at
03:42:15Z: 216 MiB -> 302 MiB (+85,721,088 B), burst velocity 17.1
MB/s, TTE 44.38s, Warning — 2.7s below the 47.11s line. With the step
rate (0.82 MiB/s) the reading TTE was ~900s and the projected TTE
~867s, both Normal. The v2 loop fix holds on v18 (~1 status write per
poll), and the pipeline ran end to end on the Warning: pause,
checkpoint, cleanup, Recovery -> Normal. The recipe also drifted from
its prediction: the first sample was 130 MiB not 100 MiB, and the
sensor interval was ~100s not 90s, so the jumps were 85.7 MiB not
76.5 MiB.

Root cause: only two value changes existed at jump 2, and v4 needs
three (the prior rate comes from the two changes before the newest
one), so the suppression never engaged.

Fix: engage the suppression one change earlier. With three or more
changes the v4 rule is unchanged. With exactly two changes the prior
rate comes from the first observed value to the previous change — the
first jump — over one sensor refresh (the projection cap the
controller passes, 90s), not over the time from the first sample to
the change. The value only moves at refreshes, so the first jump is
one refresh of growth whatever phase the first sample fell in; the
time from the first sample to the change can be a few seconds while
the growth is a whole refresh, and dividing by it would read a steady
fill as tens of MB/s and let a real burst through. A table test pins
exactly that: first sample 5s before a refresh, a 90 MiB jump, then
a 340 MiB jump — over the refresh the prior rate is 1 MiB/s and the
340 MiB jump is a burst; over the raw 5s it would be 18 MiB/s and the
burst would pass as a step. With fewer than two changes, no refresh
given, or a falling prior rate, the burst stands (safe default). The
trace harness is unchanged. A bulk write landing inside the initial
interval (for example the prefill, if the policy starts before the
app) inflates the prior rate the same way a bulk write inside v4's
prior interval would — the same class of risk v4 already accepts,
bounded the same way — which is why the live-check recipe keeps the
prefill out of the initial interval (policy after the app is Ready,
prefill already in the first sample).

Replay numbers (unit tests, not a live run): (a) a sustained fill at
1 MiB/s, stepping 90 MiB every 90s, 620 MiB prefill — at the t=180s
step poll, with only two changes, the velocity is the regression
slope 27/14 MiB/s (~1.93 MiB/s), TTE ~116.15s, Normal; on v4 code
the burst rate (18 MiB/s) gives TTE ~12s, Critical. At t=360s, 90s
after the last change, the held step rate (1 MiB/s) projects 890 MiB
to 980 MiB, TTE 44s, Warning on projection while the reading TTE
(134s) is still Normal. (b) The v4 live run replayed with its exact
numbers (first sample 130,105,344 B, jumps of 85,721,088 B at t=86s
and t=187s): at the second step poll the velocity is the regression
slope, below the 17.1 MB/s burst rate, level Normal; 90s later the
held step rate (85,721,088 B over 100s on the poll grid) projects to
376,124,866 B, TTE ~813.82s, Normal. (c) An early genuine burst at
the second jump (0.5 MiB/s, stepping 45 MiB every 90s, 100 MiB
prefill, then a +295 MiB jump at t=180s): the history predicts 90
MiB, so the burst rate stands — velocity 59 MiB/s, TTE ~9.90s,
Critical promptly; the step rate alone would give TTE ~199s
(Normal). The v4 burst replay still passes (59 MiB/s, TTE ~8.37s,
Critical at t=360s). The sensor-step replays fail on v4 code (gate
reverted to three changes) and pass on v5; the burst replays pass on
both. No existing test was changed; three new replay tests and seven
new table cases were added.

Live check (InstaBox, sustained fill) — recipe corrected in two
places from the v4 recipe, both with numbers. First, the policy goes
on AFTER the app is Ready, with the prefill already in the first
sample — not before the app starts. The sensor only updates at
refreshes, so a prefill written after the policy starts appears at
the first refresh (jump 1), not the first sample: with the policy
before the app, jump 1 is prefill plus one period of fill (~126.5
MiB at a 50 MiB prefill), burst velocity ~25.3 MB/s, TTE ~35.5s,
Critical at jump 1. Second, the prefill is 70 MiB, not 50 or 100.
Warning on projection with the reading still Normal needs a step
value in 907.5-943.9 MiB (reading TTE above the 94.23s Notice line,
projection at age 90s below the 47.11s Warning line); with 90s steps
of 76.5 MiB, prefill 70 puts a step at about 911 MiB, prefill 50 puts
steps at about 891 and 968 MiB (both outside), and prefill 100 puts
about 941 MiB (inside for 90s steps, outside at 950 MiB for 100s steps).
Prefill 70 works for the 90-100s periods actually observed. Expected:
jump 1 Notice (burst TTE ~52s), jump 2 suppressed by v5 to Normal,
Warning on projection at reading ~911-920 MiB, about 16 minutes in,
reading TTE ~122-132s (Normal). Sensitivity: the crossing depends on
a step landing in that window, which depends on the first sample and
the actual sensor period — at 80s or 160s periods no fixed prefill
lands a step in it, so the projection may cross with the reading in
Notice instead. The projection still warns first; report the actual
step values and the reading level at the crossing rather than forcing
the recipe.

### Dead reckoning v6 (fix/dead-reckoning, on top of v5)

The v5 live run on InstaBox (9 Dec 2026, manager v19, run 3,
sustained fill 0.85 MiB/s, 1 GiB limit, 5s poll, prefill 70 MiB,
policy after the app was Ready) showed the v5 burst suppression
works live — jumps 2-9 all suppressed, velocities 0.88-2.07 MB/s,
TTE ticking down ~5s per poll as the age grew, exactly as designed
— but the criterion was still not met. Jump 10 at 04:33:03Z:
777.2 MB -> 875.5 MB (+98,222,080 B). At the jump poll the slope
was 2,104,759 B/s, TTE 93.66s, Notice. One poll later the slope was
3,507,931 B/s, TTE 50.96s, Notice. Two polls later it was
4,209,518 B/s, TTE 36.51s, Critical at 04:33:13Z. Phase went Normal
-> Notice -> Critical, skipping Warning. Runs 1-2: run 1 was invalid
(policy applied before the first refresh, so the prefill was not in
the first sample); run 2 fired Warning on the burst at jump 1
(sensor period ~111s, only 1 change, so the suppression could not
engage). The loop fix holds on v19 (~1 status write per poll).

Root cause: the 6-interval/30s window is shorter than the ~60-110s
sensor period, so a step inside the window reads as a steep slope,
and the slope (via max()) beats the true step rate (0.85 MiB/s).
The slope rises as the step moves toward the centre of the window:
for a step of size J in a 7-sample window the least-squares slope is
105J/4900 at the jump poll, 175J/4900 one poll later, 210J/4900 two
polls later — the live 2.10, 3.51, 4.21 MB/s exactly. The TTE fell
~14.5s in a single 5s poll.

Fix: when the most recent change is a sensor step, the velocity is
the step rate — the slope (and the burst) must not exceed it in that
regime; otherwise the current max() stands. The verdict comes from
the v4/v5 detector, factored so both verdicts share the comparison
(newestChanges + changeIsSensorStep; burstIsSensorStep keeps its
latest-sample requirement, behaviour unchanged). The verdict must
cover the change even after the value has gone flat again, because
the slope reads the step for as long as it is inside the window. A
genuine burst still goes Critical: the detector returns false, so
max() stands. On smooth data the detector fires and the velocity
becomes the step rate, which is the consecutive slope there; on
steady smooth data that is the same as the regression, and when the
data is noisy the detector returns false and the regression
smoothing is retained.

Replay numbers (unit tests, not a live run): (a) a sustained fill at
1 MiB/s, stepping 90 MiB every 90s, 620 MiB prefill — at the t=270s
step poll and the two polls after it, the velocity is the step rate
(1 MiB/s), TTE 134s, 129s, 124s, Normal; on v5 code the slope gives
1.93, 3.21, 3.86 MiB/s, TTE 69.48s, 36.69s, 24.74s, Notice ->
Critical -> Critical, skipping Warning. At t=360s the held step
rate projects 890 MiB to 980 MiB, TTE 44s, Warning on projection
while the reading TTE (134s) is still Normal. (b) The v5 live run
jump 10 replayed with its exact jump size (98,222,080 B, steps
110s apart, step rate 892,928 B/s): at the jump poll and the two
polls after it the velocity is the step rate, TTE 222.10s, 217.10s,
212.10s, Normal; the regression-only slope on the same samples is
the live sequence 2,104,759 B/s at the jump poll, 4,209,518 B/s two
polls later. (c) Genuine bursts still Critical promptly, including
an early one (59 MiB/s, TTE ~9.90s at the second jump; the v4 burst
replay still passes at 59 MiB/s, TTE ~8.37s). The sensor-step
replays fail on v5 code (gate reverted) and pass on v6; the burst
replays pass on both. Three existing tests updated: the v4/v5
step-poll assertions now pin the step rate instead of the regression
slope — same strictness, new correct values, with the v5 regression
kept as a contrast. Two new replay tests added.

Live check (InstaBox, sustained fill) — recipe unchanged from v5:
policy after the app is Ready, prefill 70 MiB, fill 0.85 MiB/s.
Expected: jump 1 Notice, jumps 2+ suppressed, Warning on
projection at reading ~911-920 MiB, about 16 minutes in, reading
TTE ~122-132s (Normal). Jump 1 remains a coin flip by design (no
history, so the burst stands; Notice vs Warning depends on the
sensor period) — not a defect; the criterion is about the
projection, which is what the slope blocked.

### Live check results (InstaBox, 9 Dec 2026, manager v20)

Three sustained-fill runs, 1 GiB limit, 5s poll, prefill 70 MiB, fill
0.85 MiB/s, policy applied after the app was Ready with the prefill
already in the first sample. All three met the criterion: Warning fired
on a poll where the reading alone was Normal (reading TTE above the
94.23s Notice line) but the projection crossed the 47.11s Warning line.
The velocity at every Warning poll is the step rate (0.84-0.89 MB/s),
not the burst and not the inflated slope. Jump 1 in each run went
Notice on the burst, by design (no history, so the burst stands); the
suppression engaged from jump 2 onward, and the projected TTE ticked
down ~5s per poll as the age grew. The status write rate stayed at
about one per 5s poll in all three runs (run 1: 179 writes in 15 min;
run 2: 235 in 20 min; run 3: 227 in 20 min) — the v2 loop fix holds on
v20. After each Warning the pipeline ran end to end: pause confirmed,
checkpoint verified at level restore, cleanup reclaimed, Recovery ->
Normal.

| Run | Warning poll (eventTime) | Reading | Reading TTE | Projected TTE | Velocity | Checkpoint | Pause | Cleanup |
|---|---|---|---|---|---|---|---|---|
| 1 | 2026-12-09T05:09:04Z | 964,747,264 B | 123.72 s | 43.10 s | 881,022 B/s | 1,038,194,688 B | <1 s | 2 s |
| 2 | 2026-12-09T05:30:39Z | 973,676,544 B | 106.74 s | 45.80 s | 937,574 B/s | 1,025,711,616 B | <1 s | 2 s |
| 3 | 2026-12-09T05:49:56Z | 970,108,928 B | 113.78 s | 42.90 s | 910,787 B/s | 1,032,844,800 B | <1 s | 2 s |

Phase path in all three runs: Normal -> Notice -> Warning -> Critical
-> Recovery -> Normal. First samples (prefill in the first sample):
run 1 123,592,704 B, run 2 78,946,304 B, run 3 125,378,560 B. Jump 1
Notice polls: run 1 TTE 51.50s (burst 16,787,046 B/s), run 2 TTE
56.55s (burst 16,072,704 B/s), run 3 TTE 68.33s (burst 12,858,163
B/s). Cleanup reclaimed: run 1 1,037,775,559 B, run 2 1,025,297,506 B,
run 3 1,032,427,822 B. Pause is Paused minus PhaseChanged (both in the
same second in all three runs); cleanup is CleanupCompleted minus
CheckpointVerified (2s in all three, second precision).

### Laptop live check (k3d, 9 Dec 2026, manager v17)

Three sustained-fill runs on the laptop k3d cluster, recipe unchanged
from the InstaBox v6 check: 1 GiB limit, 5s poll, prefill 70 MiB, fill
0.85 MiB/s, policy applied only after the Summary value already showed
the prefill so the first sample contained it. Warning fired on the
projection in all three runs, and the status write gate held at exactly
one write per 5s poll (212, 208 and 205 writes over 1060.8s, 1040.6s
and 1025.4s; no second-scale bursts). The velocity at every Warning
poll was the step rate (0.81-0.84 MiB/s), and the projected TTE ticked
down ~5s per poll as the age grew.

The reading level at the cross is the sensitivity the InstaBox recipe
note above records: this cluster's sensor period was ~64-98s, not the
90-100s the 70 MiB prefill was tuned for, so the triggering step landed
at 938.8-952.4 MiB instead of 907.5-943.9 MiB. Runs 1 and 3 crossed
with the reading TTE above the 94.23s Notice line (Normal); run 2's
step landed at 952.4 MiB and crossed with the reading TTE 85.67s
(Notice), so the strict "reading alone Normal" criterion held in 2 of 3
runs. The projection still raised Warning before the reading did in
every run.

| Run | Warning poll (eventTime) | Reading | Reading TTE | Projected TTE | Velocity | Age |
|---|---|---|---|---|---|---|
| 1 | 2026-12-09T17:56:41.828951Z | 984,399,872 B (938.80 MiB) | 101.12 s (Normal) | 45.29 s | 883,529 B/s | 55.83 s |
| 2 | 2026-12-09T18:15:19.381638Z | 998,686,720 B (952.42 MiB) | 85.67 s (Notice) | 45.29 s | 876,080 B/s | 40.38 s |
| 3 | 2026-12-09T18:35:07.183832Z | 993,329,152 B (947.31 MiB) | 94.41 s (Normal) | 43.23 s | 851,716 B/s | 51.18 s |

Phase path in all three: jump 1 Normal -> Notice -> Normal (the
coin-flip burst), then Normal -> Notice -> Warning on the projection.
The runs were stopped at Warning to capture the crossing, so no
checkpoint/pause/cleanup times are recorded here.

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

## Packaging and overhead (step 9)

- The chart lives at `charts/mayday`: the CRD under `crds/`, a ServiceAccount,
  the narrowed manager ClusterRole, the leader-election Role, and one controller
  Deployment. `make helm-crds` copies the generated CRD into the chart;
  `make helm-lint` lints and renders it. `docs/INSTALL.md` carries the Section 12
  install contract, the Policy sample, the protectability checklist, the
  warning-only caveat, verify/upgrade/uninstall steps and the overhead result.
- RBAC is now the Section 5.3 set, not the scaffold default: Pods
  `get/list/watch`, `nodes/proxy` `get`, Policies `get/list/watch`, Policy status
  `get/update/patch`, events `create/patch`. The main-resource write verbs and the
  unused finalizer permission are gone. `nodes/proxy` is the verified k3s path for
  `/api/v1/nodes/<node>/proxy/stats/summary`; the guide's `nodes/stats` spelling
  does not exist there, and widening it would not help.
- CRDs in `crds/` are installed on first install and are never upgraded or deleted
  by Helm. `docs/INSTALL.md` tells operators to re-apply the CRD after a chart
  upgrade; the step-7 incident (the API server silently dropping a new status
  field) is the reason. `helm uninstall` leaves the CRD and the workloads alone.
- Fresh-cluster check: a new k3d cluster (`mayday-helm-test`), the v13 image
  imported, `helm install mayday charts/mayday -n mayday-system --create-namespace`
  created the CRD, RBAC and a Ready controller; a sample Policy reached
  `phase: Normal`. `helm uninstall` removed the release but left the CRD, and the
  cluster was deleted afterwards.

### Benchmark 4 - controller overhead (step 9)

Method: one Policy, 10s poll, one then three `pillow-app` Pods with a 1Gi
ephemeral limit on one node. The manager exposed metrics over a temporary HTTP
endpoint; `process_cpu_seconds_total`, `process_resident_memory_bytes` and
`rest_client_requests_total` were scraped at the ends of a 180s window, with
`kubectl top` sampled every 20s for the cgroup working set. Leader election was
on, matching the chart default.

| Protected Pods | CPU avg | CPU peak (`top`) | Working set | RSS | API requests |
|---|---|---|---|---|---|
| 1 | 1.61m | 3m | 18Mi | 48.5Mi | 41.7/min |
| 3 | 1.71m | 3m | 19Mi | 49.3Mi | 41.1/min |

The API rate is flat because the Summary API is polled once per node, not once
per Pod; the marginal Pod cost is effectively zero. In the v13 runs the window
held about 6 GETs/min (the Summary reads) and 36 PUTs/min (roughly 30
leader-election lease renewals plus one status write per poll). The 50m/64Mi
request budget is not close to binding; the 500m/256Mi limit stays as shipped.

The CPU limit is deliberately above the Section 13 starting budget of 250m. The
step-8 checkpoint flood produced manager liveness timeouts at a 500m ceiling, so
cutting it to 250m would make a known-bad burst tighter. The memory limit rises
from the kustomize manifest's 128Mi to 256Mi for the same burst headroom; the
steady-state working set is 18-19Mi. Leader election is on by default because it
makes a rolling update safe with one replica. Setting `leaderElection=false`
makes the chart switch the Deployment to `Recreate` so two controllers cannot
overlap; the API rate then drops to roughly 11/min, and `docs/INSTALL.md` says so.

The benchmark caught one real bug: with three equal-usage Pods, `worstPod` broke
ties by list order, so `observedPod` flipped every poll and emitted 19
`WorstPodChanged` events in three minutes. The v13 tie-break is the Pod name; the
rerun had no churn and the same 3-Pod API rate as the 1-Pod run. Unit tests cover
the tie and the case where a larger usage must still win.

## Algorithm selection on recorded traces (step 10)

- Five traces were recorded once on the k3d node and are checked in under
  `test/traces/` with their notes: `steady`, `linear`, `noisy`, `burst`,
  `falling`. Each is one Pod's `ephemeral-storage.usedBytes` from the kubelet
  Summary API, sampled once a second; the replay subsamples at the controller's
  10s poll. The traces were not edited after recording. `hack/record_trace.py`
  and `hack/record-traces.sh` recreate them; recording starts only after the
  initial fill is visible, so the 0-to-prefill transient is not scored.
- The replay (`internal/predict/trace_test.go`) runs every algorithm through the
  real `NextLevel` rule with the step-10 warning budget: T_required 70s
  (5+10+30+5+10+10) plus a 10s decision margin. This keeps the score comparable
  with the traces it was recorded against; the current `warningConfig` has
  measured Pause and Cleanup and a smaller total. A warning is timely when its
  lead is at least 70s; a crossing with no timely warning is missed; a warning on
  a trace that never crosses is false.
- Cluster fact: this kubelet refreshes `ephemeral-storage.usedBytes` in steps of
  roughly 75s while its measurement timestamp advances every second. The
  controller therefore sees stale-looking steps, not a smooth line, and a fast
  fill can cross the limit between refreshes. The traces are short on distinct
  readings for that reason; it is the real input, not an artefact to smooth out.

### Benchmark 1 - warning lead (seconds before the crossing)

Without the burst check, so the five estimators are compared on their own:

| Trace | A | B | C | D | E |
|---|---|---|---|---|---|
| linear (crossing 202s) | 102 | 102 | 92 | 102 | 82 |
| noisy (crossing 188s) | 108 | 108 | 108 | 108 | 88 |
| burst (crossing 353s) | 183 | 63 | 63 | 183 | 43 |

With the last-interval burst check added, all five reach the same lead on every
trace: 102s, 108s and 183s. Once a jump is in the last interval the check sets
the velocity, so the averaging choice no longer changes the warning moment. That
is the point of the check, and it is what the shipped estimator uses.

### Benchmark 3 - false vs missed warnings

Without the burst check:

| Algorithm | Timely | Missed | False |
|---|---|---|---|
| A | 3/3 | 0 | 0 |
| B | 2/3 | 1 | 0 |
| C | 2/3 | 1 | 0 |
| D | 3/3 | 0 | 0 |
| E | 2/3 | 1 | 0 |

With the burst check, every algorithm is 3/3 timely, 0 missed, 0 false. The
misses are all the `burst` trace: B, C and E warn at 63s/63s/43s, below the 70s
budget, because the 60s window dilutes the 200MiB single-job jump. A and D see
the jump in the last interval and warn with a 183s lead. The check is therefore
not optional for a windowed estimator; it is what turns C's miss into a timely
warning. `steady` and `falling` produced no warning from any algorithm.

### Prediction error

Relative error of the TTE at the warning moment, and the median error over every
pre-crossing poll, without the burst check:

| Trace | A | B | C | D | E |
|---|---|---|---|---|---|
| linear warn / median | 90% / 90% | 41% / 21% | 38% / 36% | 75% / 69% | 38% / 34% |
| noisy warn / median | 97% / 97% | 82% / 76% | 72% / 77% | 92% / 63% | 81% / 80% |
| burst warn / median | 88% / 91% | 61% / 26% | 39% / 39% | 71% / 69% | 52% / 36% |

C has the lowest warning-time error on all three crossings. B's median is lower
on `linear` and `burst`, but its warning-time error is worse and it misses the
burst without the check; D's median is flattered by the noisy trace. The
warning-time error is the number that decides whether the 70s budget is met, so
it carries the most weight.

### Burst response, falling behaviour and cost

The burst trace is the Section 14.3 exam: 400MiB prefill, one 200MiB job that
lands between polls, a 60s idle, then a 5MiB/s fill to the limit. Without the
check, B, C and E warn late (63s, 63s, 43s) and miss the budget; with the check,
all five warn with a 183s lead. The check also keeps a one-off jump from being
averaged away: A's last-interval slope is the reason it already meets the budget
on its own. The `falling` trace produced no warning from any
algorithm, so none of them invent a crossing from a negative slope.

Computation cost per estimate (`go test -bench`, 200k iterations):
A 215ns, B 292ns, C 297ns, D 263ns, E 778ns. E's pairwise median is 2.6x C for
no gain on the warning-time error; C is within 2% of B's cost.

### Winner

C, least-squares over the newest six intervals, plus the last-interval burst
check, is what `predict.Estimate` ships. Before the check it has the lowest
warning-time error on every crossing; with the check it is 3/3 timely, 0 missed
and 0 false. B is marginally cheaper and has a lower median on two traces, but
its warning-time error is worse and it also misses the burst without the check.
E costs 2.6x for no warning-time gain. A is kept as the baseline and B, D and E
stay in `algorithms.go` for the replay harness; the harness and the five traces
are checked in so the choice can be re-run. The replay keeps a frozen 70s
budget (traceUpload 30s) so the benchmark stays comparable; the shipped
controller sizes Upload per reconcile from the measured 8.9 ms/MiB
(`predict.UploadDuration`, audit fix Dec 6).

## Status per build step

| Step | State |
|---|---|
| 0. Tool check | done |
| 1. Scaffold + CRD types | done |
| 2. v1 watch and log | done: selector-matched Pods from cache, per-node Summary poll at the Policy interval, bounded history keyed by Pod UID, worst Pod in status, events + logs for per-Pod detail. Pod events map to Policies through a field index on `spec.selector.matchLabels` (gap 2, Dec 10), so no full Policy list is read per Pod event; matchExpressions-only Policies go through an expressions bucket and every candidate is verified against its full selector. The second clientset stays by design (gap 3, Dec 10): the manager's typed client has no raw path for the node-proxy Summary call, and hand-rolling one would duplicate client-go's config defaults. |
| 3. Prediction (algorithm A) | done: `internal/predict` computes the latest-pair slope and TTE; status carries velocity, TTE, quality, sample count, measurement time and window. A synthetic replay test passes. Superseded at step 10: the shipped estimator is C (least-squares over six intervals) plus the burst check. |
| 4. State machine + warning levels | done: `predict.NextLevel` applies the Section 6 warning rule (`TTE <= T_required + margin`) with immediate escalation and 1.5x / 3x hysteresis on de-escalation; `status.phase` is published and events fire only on transitions. A live filler on k3d reached Notice then Critical. Only the Pod-limit risk path is wired; node pressure and the action cooldowns wait for Sections 5.2 and 8-10. Upload in `warningConfig` is sized per reconcile from measured throughput (8.9 ms/MiB, Benchmark 2); Pause and Cleanup are measured at 0.87ms and 2.06s (step 7 timing runs) and budgeted at 1ms and 3s. Checkpoint, Verify, Buffer and the margin remain estimates. |
| 5. Pause / resume | done: the controller calls the app contract on phase transitions (pause at Warning or worse, resume at Normal, Recovery stays paused); `examples/pillow-app` implements pause/resume with the readiness split and a burst writer. Live check on k3d: the Pod stopped filling, stayed Running with 0 restarts, `/readyz` 503, `/healthz` 200. |
| 6. Checkpoint (v3a) | done: app-direct multipart upload to the S3-compatible backend (SeaweedFS on this host, Rook Ceph RGW target), manifest, six-point verification up to `restore`. Benchmark 2 recorded. |
| 7. Cleanup (v3b) | done: candidate manifest, stable fencing lease, tombstone/quarantine/revalidate/delete in the example app, replayable report, Summary-API measured reclamation. Benchmark 5 recorded above. |
| 8. Slow resume + retry budget | done: the example app ramps intake 10% -> 50% -> 100% in 5s steps; `Recovery` gates resume on verified + measured cleanup and returns to Normal after a 30s settle; the flood client ships full-jitter backoff, `Retry-After`, a ~10% retry budget and idempotency keys. Two 30-job flood runs passed with no second Critical and 0 restarts (section above). |
| 9. Packaging + overhead | done: Helm chart at `charts/mayday` (CRD, Section 5.3 RBAC, one Deployment), `docs/INSTALL.md`, fresh-cluster install/uninstall verified. Benchmark 4: 1.6-1.7m CPU, 18-19Mi working set, ~41 API requests/min flat from 1 to 3 Pods on one node, against a 50m/64Mi request budget. |
| 10. Algorithm selection | done: five estimators replayed over the five recorded traces at the 10s poll; C (least-squares over six intervals) plus the last-interval burst check ships as `predict.Estimate`. Benchmarks 1 and 3 reported above; traces and the replay harness are checked in. |

## End-to-end tests

`test/e2e` runs against a dedicated kind cluster and needs the internet: it
creates a `curl-metrics` Pod from `curlimages/curl:latest` to probe the
metrics endpoint, and the image is pulled from the public registry. On a host
without internet (this lab included) the e2e suite cannot run as written;
import the image into the cluster first (`kind load docker-image` or the
k3d equivalent) instead of swapping the image without evidence.

