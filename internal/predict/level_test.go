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

func seconds(v float64) *float64 { return &v }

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

// TestUploadDurationFromMeasuredThroughput pins the Benchmark 2 measurement
// (docs/BUILD-NOTES.md): about 8.9 ms per MiB, so a 1 GiB checkpoint takes
// about 9.1s, close to the measured 9.16s.
func TestUploadDurationFromMeasuredThroughput(t *testing.T) {
	for _, tt := range []struct {
		size int64
		want time.Duration
	}{
		{0, 0},
		{-1, 0},
		{1 << 20, 8900 * time.Microsecond},  // 8.9 ms per MiB
		{100 << 20, 890 * time.Millisecond}, // measured 1.04s for the full pipeline
		{1 << 30, 9113*time.Millisecond + 600*time.Microsecond}, // measured 9.16s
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
		Required:       Required{Buffer: 60 * time.Second}, // warning budget 70s
		DecisionMargin: 10 * time.Second,
	}

	tests := []struct {
		name    string
		current Level
		risk    Risk
		want    Level
	}{
		{"normal with plenty of time", LevelNormal, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: seconds(200)}, LevelNormal},
		{"normal enters notice", LevelNormal, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: seconds(100)}, LevelNotice},
		{"normal enters warning", LevelNormal, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: seconds(70)}, LevelWarning},
		{"normal enters critical", LevelNormal, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: seconds(60)}, LevelCritical},
		{"crossed threshold is critical", LevelNormal, Risk{UsageBytes: 1000, ThresholdBytes: 1000}, LevelCritical},
		{"unknown TTE holds normal", LevelNormal, Risk{UsageBytes: 100, ThresholdBytes: 1000}, LevelNormal},
		{"unknown TTE holds warning", LevelWarning, Risk{UsageBytes: 100, ThresholdBytes: 1000}, LevelWarning},
		{"unknown TTE with a good estimate is safe", LevelCritical, Risk{UsageBytes: 100, ThresholdBytes: 1000, Quality: QualityOK}, LevelNormal},
		{"stale estimate holds warning", LevelWarning, Risk{UsageBytes: 100, ThresholdBytes: 1000, Quality: QualityStale}, LevelWarning},
		{"warning holds inside hysteresis", LevelWarning, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: seconds(100)}, LevelWarning},
		{"warning drops to notice", LevelWarning, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: seconds(106)}, LevelNotice},
		{"critical holds inside hysteresis", LevelCritical, Risk{UsageBytes: 900, ThresholdBytes: 1000, TimeToThresholdSeconds: seconds(80)}, LevelCritical},
		{"critical holds while usage is high", LevelCritical, Risk{UsageBytes: 990, ThresholdBytes: 1000, TimeToThresholdSeconds: seconds(200)}, LevelCritical},
		{"critical drops once usage and TTE recover", LevelCritical, Risk{UsageBytes: 900, ThresholdBytes: 1000, TimeToThresholdSeconds: seconds(91)}, LevelNotice},
		{"notice holds inside hysteresis", LevelNotice, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: seconds(200)}, LevelNotice},
		{"notice returns to normal", LevelNotice, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: seconds(211)}, LevelNormal},
		{"recovery waits for explicit completion", LevelRecovery, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: seconds(200)}, LevelRecovery},
		{"recovery ignores a notice", LevelRecovery, Risk{UsageBytes: 100, ThresholdBytes: 1000, TimeToThresholdSeconds: seconds(100)}, LevelRecovery},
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

// TestNextLevelNoFlap replays readings that alternate across a boundary. Without
// hysteresis the level would change on every sample.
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
					TimeToThresholdSeconds: seconds(tte),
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
