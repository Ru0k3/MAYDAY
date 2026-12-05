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

package main

import (
	"testing"
	"time"
)

func TestRetryBudgetCapsAndRefills(t *testing.T) {
	b := newBudget(100) // 10 retries
	for i := 0; i < 10; i++ {
		if !b.take(time.Second) {
			t.Fatalf("retry %d refused inside a full budget", i)
		}
	}
	if b.take(0) {
		t.Fatal("budget did not cap retries")
	}

	// Time passing refills it; moving the clock is the test's job.
	b.last = time.Now().Add(-10 * time.Second)
	if !b.take(time.Second) {
		t.Fatal("budget did not refill over time")
	}
}

func TestNextWaitStaysUnderTheCap(t *testing.T) {
	for attempt := 1; attempt < 12; attempt++ {
		if wait := nextWait(0, "", attempt); wait < 0 || wait >= 30*time.Second {
			t.Fatalf("attempt %d wait = %s, want [0, 30s)", attempt, wait)
		}
	}
	if wait := nextWait(0, "2", 1); wait >= 30*time.Second {
		t.Fatalf("wait with Retry-After = %s, want below the cap", wait)
	}
}
