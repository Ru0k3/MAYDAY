# Recorded usage traces

These are the traces the five Section 6.2 algorithms are scored against. The
rule from the build guide is simple: a trace is recorded once and never edited
to make an algorithm look better. If a workload shape is wrong, record a new
trace next to it and say so in the note.

Each file is one Pod's `ephemeral-storage.usedBytes` as the kubelet Summary API
reported it, sampled once a second through the node proxy. Recording starts when
the workload's initial fill is first visible, so the startup transient (0 to
prefill) is not scored as growth; the algorithms are scored on the running
workload, not on a write that happened before the series began. The controller
polls the same source every 10 seconds; the replay subsamples these recordings
at that cadence. The `threshold_bytes` is the Pod's ephemeral-storage limit
(1Gi for this suite).

```json
{
  "name": "linear",
  "note": "100MiB prefill then 20MiB every 4s; 1Gi limit",
  "recorded_at": "2026-12-06T...",
  "interval_seconds": 1,
  "threshold_bytes": 1073741824,
  "samples": [{"t": 0, "used_bytes": 0}]
}
```

| Trace | Shape | Expected |
|---|---|---|
| `steady` | 400MiB once, then idle | no crossing, no warning |
| `linear` | 5MiB/s from 100MiB | crossing, warning before it |
| `noisy` | 40/10/30/20MiB jobs every 2s | crossing, warning before it |
| `burst` | 400MiB, one 200MiB job at 140s, 60s idle, then 5MiB/s | crossing; the last-interval check should warn earlier than a 60s window |
| `falling` | 850MiB, then 50MiB deleted every 2s | no crossing, no warning |

`hack/record-traces.sh` recreates the whole suite on the dev cluster. Recording
takes about 20 minutes because the kubelet's ephemeral-storage value is refreshed
in coarse steps, so several minutes of wall clock do not translate into many
distinct readings. That coarseness is part of the evidence, not an artefact to
smooth out.
