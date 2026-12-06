#!/usr/bin/env bash
# Record the step-10 trace suite on the k3d dev cluster.
#
# Each trace is one Pod writing to an emptyDir with a 1Gi ephemeral-storage
# limit. The kubelet Summary value is sampled once a second through the node
# proxy, which is the same source and cadence the controller uses. The
# --wait-usage value makes recording start only after the initial fill is
# visible, so the startup transient is not scored as growth. Run this once; the
# JSON under test/traces/ is the recorded artifact and is never edited to
# flatter an algorithm (docs/BUILD-NOTES.md, step 10).
set -euo pipefail
cd "$(dirname "$0")/.."

record() {
  local name=$1 duration=$2 wait=$3 note=$4 script=$5
  if [ "$#" -gt 0 ] && [ -n "${ONLY:-}" ] && ! printf '%s\n' $ONLY | grep -qx "$name"; then
    return 0
  fi
  python3 hack/record_trace.py \
    --name "$name" --duration "$duration" --wait-usage "$wait" --note "$note" \
    --out "test/traces/$name.json" --script "$script"
}

# Flat: one fill, then idle. Any warning here is a false positive.
record steady 90 350Mi \
  "400MiB written once then idle; 1Gi limit" \
  'dd if=/dev/zero of=/data/base bs=1M count=400 conv=fsync status=none; sleep 400'

# Smooth fill at 5MiB/s from 100MiB: crossing near 185s.
record linear 280 80Mi \
  "100MiB prefill then 20MiB every 4s; 1Gi limit" \
  'dd if=/dev/zero of=/data/base bs=1M count=100 conv=fsync status=none; i=0; while true; do i=$((i+1)); dd if=/dev/zero of=/data/f-$i bs=1M count=20 conv=fsync status=none; sleep 4; done'

# Noisy fill: job sizes 40/10/30/20MiB every 2s, mean 12.5MiB/s.
record noisy 260 80Mi \
  "100MiB prefill then 40/10/30/20MiB jobs every 2s; 1Gi limit" \
  'dd if=/dev/zero of=/data/base bs=1M count=100 conv=fsync status=none; i=0; while true; do i=$((i+1)); case $((i%4)) in 0) n=40;; 1) n=10;; 2) n=30;; 3) n=20;; esac; dd if=/dev/zero of=/data/f-$i bs=1M count=$n conv=fsync status=none; sleep 2; done'

# Single-job burst: 400MiB, idle, one 200MiB job lands between polls, then a
# 5MiB/s fill that crosses. The 60s window dilutes the jump; the last-interval
# check should warn well before the windowed slope does.
record burst 520 350Mi \
  "400MiB prefill, one 200MiB job after 140s, idle 60s, then 20MiB/4s; 1Gi limit" \
  'dd if=/dev/zero of=/data/base bs=1M count=400 conv=fsync status=none; sleep 140; dd if=/dev/zero of=/data/burst conv=fsync status=none bs=1M count=200; sleep 60; i=0; while true; do i=$((i+1)); dd if=/dev/zero of=/data/f-$i bs=1M count=20 conv=fsync status=none; sleep 4; done'

# Falling: 850MiB in files, then delete 50MiB every 2s. No crossing.
record falling 140 750Mi \
  "850MiB in 17 files then delete one 50MiB file every 2s; 1Gi limit" \
  'i=0; while [ $i -lt 17 ]; do i=$((i+1)); dd if=/dev/zero of=/data/chunk-$i bs=1M count=50 conv=fsync status=none; done; sleep 100; i=0; while [ $i -lt 17 ]; do i=$((i+1)); rm -f /data/chunk-$i; sleep 2; done; sleep 120'

kubectl delete namespace mayday-traces --ignore-not-found --wait=true >/dev/null 2>&1 || true
echo "recorded: $(ls test/traces/*.json | wc -l) traces"
