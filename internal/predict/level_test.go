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

package predict

import (
	"testing"
	"time"
)

func TestRequiredTotal(t *testing.T) {
	r := Required{
		Pause:      1 * time.Second,
		Checkpoint: 2 * time.Second,
		Upload:     3 * time.Second,
		Verify:     4 * time.Second,
		Cleanup:    5 * time.Second,
		Buffer:     6 * time.Second,
	}
	if got, want := r.Total(), 21*time.Second; got != want {
		t.Errorf("Total = %s, want %s", got, want)
	}
}

// TestShippedCleanupBudget locks warningConfig Cleanup in the controller.
// It also locks the bands for a 1 GiB threshold.
// The decision date is 10 Dec 2026.
// See docs/BUILD-NOTES.md.
// Cleanup stays 3s.
// The slowest measured cleanup takes 2.057s.
// Step 7 timing runs gave that value.
// The 8s value came from a node-wide API stall.
// Nobody measured 8s as a cleanup duration.
// Cleanup in the stall run took 0.66ms from the replay cache.
// A Cleanup increase moves each band by the same amount.
// Thus a change here must also re-tune two test sets.
// Re-tune the live-check recipe.
// Also re-tune the dead-reckoning replay tests that lock these lines.
func TestShippedCleanupBudget(t *testing.T) {
	cfg := dca1620Budget()
	if got := cfg.Required.Cleanup; got != 3*time.Second {
		t.Errorf("Cleanup = %s, want 3s", got)
	}
	if got, want := cfg.Required.Total(), 37*time.Second+114*time.Millisecond+600*time.Microsecond; got != want {
		t.Errorf("Total = %s, want %s", got, want)
	}

	required := cfg.Required.Total().Seconds()
	warning := required + cfg.DecisionMargin.Seconds()
	risk := func(tte float64) Risk {
		return Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: &tte, Quality: QualityOK}
	}
	if got := NextLevel(LevelNormal, risk(required), cfg); got != LevelCritical {
		t.Errorf("TTE at required (%vs) = %s, want Critical", required, got)
	}
	if got := NextLevel(LevelNormal, risk(warning), cfg); got != LevelWarning {
		t.Errorf("TTE at warning (%vs) = %s, want Warning", warning, got)
	}
	if got := NextLevel(LevelNormal, risk(2*warning), cfg); got != LevelNotice {
		t.Errorf("TTE at twice warning (%vs) = %s, want Notice", 2*warning, got)
	}
}

// TestUploadDurationFromMeasuredThroughput locks the Benchmark 2 measurement.
// See docs/BUILD-NOTES.md.
// Throughput is about 8.9 ms per MiB.
// Thus a 1 GiB checkpoint takes about 9.1s.
// This value is close to the measured 9.16s.
func TestUploadDurationFromMeasuredThroughput(t *testing.T) {
	for _, tt := range []struct {
		size int64
		want time.Duration
	}{
		{0, 0},
		{-1, 0},
		{1 << 20, 8900 * time.Microsecond},  // 8.9 ms for each MiB.
		{100 << 20, 890 * time.Millisecond}, // The full pipeline measured 1.04s.
		{1 << 30, 9113*time.Millisecond + 600*time.Microsecond}, // Measurement gave 9.16s.
	} {
		if got := UploadDuration(tt.size); got != tt.want {
			t.Errorf("UploadDuration(%d) = %s, want %s", tt.size, got, tt.want)
		}
	}

	cfg := WarningConfig{Required: Required{Pause: 5 * time.Second, Checkpoint: 10 * time.Second, Verify: 5 * time.Second, Cleanup: 10 * time.Second, Buffer: 10 * time.Second}, DecisionMargin: 10 * time.Second}
	sized := cfg.ForSize(1 << 30)
	if got := sized.Required.Upload; got != UploadDuration(1<<30) {
		t.Errorf("ForSize upload = %s, want %s", got, UploadDuration(1<<30))
	}
	if cfg.Required.Upload != 0 {
		t.Errorf("ForSize must not mutate the original config: upload = %s", cfg.Required.Upload)
	}
}

func TestNextLevel(t *testing.T) {
	cfg := WarningConfig{
		Required:       Required{Buffer: 60 * time.Second}, // The warning budget is 70s.
		DecisionMargin: 10 * time.Second,
	}

	tests := []struct {
		name    string
		current Level
		risk    Risk
		want    Level
	}{
		{"normal with plenty of time", LevelNormal, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: new(200.0)}, LevelNormal},
		{"normal enters notice", LevelNormal, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: new(100.0)}, LevelNotice},
		{"normal enters warning", LevelNormal, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: new(70.0)}, LevelWarning},
		{"normal enters critical", LevelNormal, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: new(60.0)}, LevelCritical},
		{"crossed threshold is critical", LevelNormal, Risk{UsageBytes: 1000, ThresholdBytes: 1000}, LevelCritical},
		{"unknown TTE holds normal", LevelNormal, Risk{UsageBytes: 100, ThresholdBytes: 1000}, LevelNormal},
		{"unknown TTE holds warning", LevelWarning, Risk{UsageBytes: 100, ThresholdBytes: 1000}, LevelWarning},
		{"unknown TTE with a good estimate is safe", LevelCritical, Risk{UsageBytes: 100, ThresholdBytes: 1000, Quality: QualityOK}, LevelNormal},
		{"stale estimate holds warning", LevelWarning, Risk{UsageBytes: 100, ThresholdBytes: 1000, Quality: QualityStale}, LevelWarning},
		{"warning holds inside hysteresis", LevelWarning, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: new(100.0)}, LevelWarning},
		{"warning drops to notice", LevelWarning, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: new(106.0)}, LevelNotice},
		{"critical holds inside hysteresis", LevelCritical, Risk{UsageBytes: 900, ThresholdBytes: 1000, TimeToThresholdSeconds: new(80.0)}, LevelCritical},
		{"critical holds while usage is high", LevelCritical, Risk{UsageBytes: 990, ThresholdBytes: 1000, TimeToThresholdSeconds: new(200.0)}, LevelCritical},
		{"critical drops once usage and TTE recover", LevelCritical, Risk{UsageBytes: 900, ThresholdBytes: 1000, TimeToThresholdSeconds: new(91.0)}, LevelNotice},
		{"notice holds inside hysteresis", LevelNotice, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: new(200.0)}, LevelNotice},
		{"notice returns to normal", LevelNotice, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: new(211.0)}, LevelNormal},
		{"recovery waits for explicit completion", LevelRecovery, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: new(200.0)}, LevelRecovery},
		{"recovery ignores a notice", LevelRecovery, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: new(100.0)}, LevelRecovery},
		{"recovery escalates on a real risk", LevelRecovery, Risk{UsageBytes: 1000, ThresholdBytes: 1000}, LevelCritical},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NextLevel(tt.current, tt.risk, cfg); got != tt.want {
				t.Errorf("NextLevel(%s) = %s, want %s", tt.current, got, tt.want)
			}
		})
	}
}

// TestNextLevelNoFlap replays readings across a boundary in turn.
// Without hysteresis, the level changes at each sample.
func TestNextLevelNoFlap(t *testing.T) {
	cfg := WarningConfig{
		Required:       Required{Buffer: 60 * time.Second},
		DecisionMargin: 10 * time.Second,
	}

	for _, tc := range []struct {
		name  string
		ttEs  []float64
		first Level
	}{
		{"critical boundary", []float64{59, 61, 59, 61, 59, 61}, LevelCritical},
		{"warning boundary", []float64{69, 71, 69, 71, 69, 71}, LevelWarning},
		{"notice boundary", []float64{139, 141, 139, 141, 139, 141}, LevelNotice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := LevelNormal
			transitions := 0
			for _, tte := range tc.ttEs {
				next := NextLevel(current, Risk{
					UsageBytes:             100,
					ThresholdBytes:         1000,
					TimeToThresholdSeconds: new(tte),
				}, cfg)
				if next != current {
					transitions++
					current = next
				}
			}
			if transitions != 1 {
				t.Errorf("level changed %d times, want 1 (first=%s, last=%s)", transitions, tc.first, current)
			}
			if current != tc.first {
				t.Errorf("settled at %s, want %s", current, tc.first)
			}
		})
	}
}
