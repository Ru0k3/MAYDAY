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

package controller

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/Ru0k3/MAYDAY/internal/measure"
)

func TestSampleStoreIsBounded(t *testing.T) {
	var store sampleStore
	uid := types.UID("uid-1")
	base := time.Now()
	for i := range maxSamples + 5 {
		store.append(uid, measure.Sample{Fetched: base.Add(time.Duration(i) * time.Second), UsedBytes: int64(i)})
	}

	latest, ok := store.latest(uid)
	if !ok {
		t.Fatal("expected a sample")
	}
	if latest.UsedBytes != int64(maxSamples+4) {
		t.Errorf("latest = %d, want %d", latest.UsedBytes, maxSamples+4)
	}
	if got := len(store.samples[uid]); got != maxSamples {
		t.Errorf("window length = %d, want %d", got, maxSamples)
	}
}

func TestSampleStorePruneDropsStalePods(t *testing.T) {
	var store sampleStore
	oldUID, freshUID := types.UID("old"), types.UID("fresh")
	now := time.Now()
	store.append(oldUID, measure.Sample{Fetched: now.Add(-time.Hour)})
	store.append(freshUID, measure.Sample{Fetched: now})

	store.prune(now.Add(-time.Minute))

	if _, ok := store.latest(oldUID); ok {
		t.Error("stale Pod history survived prune")
	}
	if _, ok := store.latest(freshUID); !ok {
		t.Error("fresh Pod history was pruned")
	}
}
