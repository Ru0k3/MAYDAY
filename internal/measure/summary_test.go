/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package measure

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// Shape taken from a live k3s v1.37 node: Pods carry "ephemeral-storage",
// containers carry rootfs/logs instead, volumes carry usedBytes.
const summaryFixture = `{
  "node": {"nodeName": "node-a", "fs": {"usedBytes": 1}},
  "pods": [
    {
      "podRef": {"name": "app-0", "namespace": "default", "uid": "uid-1"},
      "ephemeral-storage": {"time": "2026-12-03T18:53:28Z", "usedBytes": 53248,
                            "availableBytes": 159199936512, "capacityBytes": 210241560576},
      "containers": [
        {"name": "app", "rootfs": {"time": "2026-12-03T18:53:23Z", "usedBytes": 32768},
                      "logs": {"time": "2026-12-03T18:53:23Z", "usedBytes": 8192}}
      ],
      "volume": [{"name": "tmp-dir", "usedBytes": 12288}]
    },
    {
      "podRef": {"name": "old-0", "namespace": "default", "uid": "uid-2"},
      "containers": [{"name": "app", "rootfs": {"usedBytes": 100}}]
    },
    {
      "podRef": {"name": "no-uid", "namespace": "default"}
    }
  ]
}`

func TestParse(t *testing.T) {
	usage, err := Parse([]byte(summaryFixture))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(usage) != 2 {
		t.Fatalf("got %d pods, want 2 (the UID-less Pod must be dropped)", len(usage))
	}

	app, ok := usage[types.UID("uid-1")]
	if !ok {
		t.Fatal("uid-1 missing")
	}
	if !app.Measured || app.UsedBytes != 53248 {
		t.Errorf("uid-1: measured=%v used=%d, want true/53248", app.Measured, app.UsedBytes)
	}
	if want := time.Date(2026, 12, 3, 18, 53, 28, 0, time.UTC); !app.Time.Equal(want) {
		t.Errorf("uid-1 time = %s, want %s", app.Time, want)
	}
	if got := app.Containers["app"]; got != 32768+8192 {
		t.Errorf("uid-1 container attribution = %d, want 40960", got)
	}
	if got := app.Volumes["tmp-dir"]; got != 12288 {
		t.Errorf("uid-1 volume attribution = %d, want 12288", got)
	}

	old, ok := usage[types.UID("uid-2")]
	if !ok {
		t.Fatal("uid-2 missing")
	}
	if old.Measured {
		t.Error("uid-2 has no ephemeral-storage block and must report Measured=false")
	}
	if old.UsedBytes != 0 {
		t.Errorf("uid-2 used = %d, want 0 so callers cannot mistake it for a reading", old.UsedBytes)
	}
}

func TestParseRejectsGarbage(t *testing.T) {
	if _, err := Parse([]byte("not json")); err == nil {
		t.Fatal("expected an error for invalid JSON")
	}
}
