#!/usr/bin/env python3
"""Record one Pod's kubelet Summary usage into a replay trace.

The trace is what the controller sees: ephemeral-storage.usedBytes for one Pod,
sampled once a second through the node proxy. Recording starts once the
workload's first fill is visible, so the startup transient is not scored as a
prediction problem. Traces are recorded once and then never edited; see
test/traces/README.md.

Usage:
  record_trace.py --name steady --duration 60 --note "..." \
      --script 'dd if=/dev/zero of=/data/base bs=1M count=400 conv=fsync'
"""

import argparse
import datetime
import json
import os
import subprocess
import sys
import time

NAMESPACE = "mayday-traces"
IMAGE = "chrislusf/seaweedfs:latest"


def kubectl(*args, stdin=None):
    return subprocess.run(
        ["kubectl", *args],
        input=stdin,
        text=True,
        capture_output=True,
        check=True,
    ).stdout


def parse_bytes(quantity):
    units = {"Ki": 1024, "Mi": 1024**2, "Gi": 1024**3}
    for suffix, scale in units.items():
        if quantity.endswith(suffix):
            return int(float(quantity[: -len(suffix)]) * scale)
    return int(quantity)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--name", required=True)
    parser.add_argument("--script", required=True, help="container shell command")
    parser.add_argument("--duration", type=int, default=120)
    parser.add_argument("--threshold", default="1Gi")
    parser.add_argument("--wait-usage", default="1Mi", help="start once usage reaches this")
    parser.add_argument("--note", default="")
    parser.add_argument("--out", required=True)
    args = parser.parse_args()

    subprocess.run(
        ["kubectl", "apply", "-f", "-"],
        input=kubectl("create", "namespace", NAMESPACE, "--dry-run=client", "-o", "yaml"),
        text=True,
        check=True,
        capture_output=True,
    )

    pod = f"""
apiVersion: v1
kind: Pod
metadata:
  name: {args.name}
  namespace: {NAMESPACE}
  labels:
    app: trace-{args.name}
spec:
  restartPolicy: Never
  containers:
  - name: writer
    image: {IMAGE}
    imagePullPolicy: IfNotPresent
    command: ["/bin/sh", "-c", {json.dumps(args.script)}]
    resources:
      requests:
        ephemeral-storage: {args.threshold}
      limits:
        ephemeral-storage: {args.threshold}
    volumeMounts:
    - name: data
      mountPath: /data
  volumes:
  - name: data
    emptyDir: {{}}
"""
    subprocess.run(
        ["kubectl", "delete", "pod", args.name, "-n", NAMESPACE, "--ignore-not-found", "--wait=true"],
        check=True,
        capture_output=True,
    )
    subprocess.run(["kubectl", "apply", "-f", "-"], input=pod, text=True, check=True, capture_output=True)
    kubectl("-n", NAMESPACE, "wait", "pod", args.name, "--for=condition=Ready", "--timeout=120s")
    node = kubectl("-n", NAMESPACE, "get", "pod", args.name, "-o", "jsonpath={.spec.nodeName}").strip()

    def used_bytes():
        summary = json.loads(
            kubectl("get", "--raw", f"/api/v1/nodes/{node}/proxy/stats/summary")
        )
        return next(
            (
                p.get("ephemeral-storage", {}).get("usedBytes")
                for p in summary.get("pods", [])
                if p.get("podRef", {}).get("namespace") == NAMESPACE
                and p.get("podRef", {}).get("name") == args.name
            ),
            None,
        )

    wait_bytes = parse_bytes(args.wait_usage)
    samples = []
    try:
        deadline = time.monotonic() + 180
        while time.monotonic() < deadline:
            used = used_bytes()
            if used is not None and used >= wait_bytes:
                break
            time.sleep(1)
        start = time.monotonic()
        while time.monotonic() - start < args.duration:
            used = used_bytes()
            if used is not None:
                samples.append({"t": round(time.monotonic() - start), "used_bytes": used})
            time.sleep(max(0.0, 1.0 - ((time.monotonic() - start) % 1.0)))
    finally:
        subprocess.run(
            ["kubectl", "delete", "pod", args.name, "-n", NAMESPACE, "--ignore-not-found", "--wait=false"],
            check=False,
            capture_output=True,
        )

    if len(samples) < 2:
        sys.exit(f"only {len(samples)} samples recorded for {args.name}")

    trace = {
        "name": args.name,
        "note": args.note,
        "recorded_at": datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds"),
        "interval_seconds": 1,
        "threshold_bytes": parse_bytes(args.threshold),
        "samples": samples,
    }
    os.makedirs(os.path.dirname(os.path.abspath(args.out)), exist_ok=True)
    with open(args.out, "w") as f:
        json.dump(trace, f, indent=1)
        f.write("\n")
    print(f"{args.name}: {len(samples)} samples -> {args.out}")


if __name__ == "__main__":
    main()
