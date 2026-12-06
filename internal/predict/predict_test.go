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
	"math"
	"testing"
	"time"
)

const gib = int64(1 << 30)

func TestEstimate(t *testing.T) {
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	at := func(seconds int) time.Time { return base.Add(time.Duration(seconds) * time.Second) }

	tests := []struct {
		name         string
		samples      []Sample
		threshold    int64
		now          time.Time
		maxAge       time.Duration
		wantVelocity float64
		wantTTE      float64
		wantTTESet   bool
		wantQuality  string
	}{
		{
			// Section 6 worked example: 2 GiB to 3 GiB in 10s, threshold 10 GiB.
			name:         "positive velocity gives a finite TTE",
			samples:      []Sample{{at(0), 7 * gib}, {at(10), 8 * gib}},
			threshold:    10 * gib,
			now:          at(10),
			maxAge:       time.Minute,
			wantVelocity: float64(gib) / 10,
			wantTTE:      20,
			wantTTESet:   true,
			wantQuality:  QualityOK,
		},
		{
			name:         "zero velocity has no finite TTE",
			samples:      []Sample{{at(0), 8 * gib}, {at(10), 8 * gib}},
			threshold:    10 * gib,
			now:          at(10),
			maxAge:       time.Minute,
			wantVelocity: 0,
			wantQuality:  QualityOK,
		},
		{
			name:         "falling usage has no imminent TTE",
			samples:      []Sample{{at(0), 9 * gib}, {at(10), 8 * gib}},
			threshold:    10 * gib,
			now:          at(10),
			maxAge:       time.Minute,
			wantVelocity: -float64(gib) / 10,
			wantQuality:  QualityOK,
		},
		{
			name:         "usage already at threshold reports zero",
			samples:      []Sample{{at(0), 8 * gib}, {at(10), 10 * gib}},
			threshold:    10 * gib,
			now:          at(10),
			maxAge:       time.Minute,
			wantVelocity: float64(2*gib) / 10,
			wantTTE:      0,
			wantTTESet:   true,
			wantQuality:  QualityOK,
		},
		{
			name:        "non-increasing timestamps reject the pair",
			samples:     []Sample{{at(10), 8 * gib}, {at(10), 9 * gib}},
			threshold:   10 * gib,
			now:         at(10),
			maxAge:      time.Minute,
			wantQuality: QualityInsufficient,
		},
		{
			name:         "stale newest sample is marked stale",
			samples:      []Sample{{at(0), 7 * gib}, {at(10), 8 * gib}},
			threshold:    10 * gib,
			now:          at(120),
			maxAge:       time.Minute,
			wantVelocity: float64(gib) / 10,
			wantQuality:  QualityStale,
		},
		{
			name:        "too few samples is insufficient",
			samples:     []Sample{{at(0), 8 * gib}},
			threshold:   10 * gib,
			now:         at(0),
			maxAge:      time.Minute,
			wantQuality: QualityInsufficient,
		},
		{
			name:         "no threshold leaves the TTE unknown",
			samples:      []Sample{{at(0), 7 * gib}, {at(10), 8 * gib}},
			threshold:    0,
			now:          at(10),
			maxAge:       time.Minute,
			wantVelocity: float64(gib) / 10,
			wantQuality:  QualityInsufficient,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Estimate(tt.samples, tt.threshold, tt.now, tt.maxAge)

			if math.Abs(got.VelocityBytesPerSec-tt.wantVelocity) > 1e-6 {
				t.Errorf("velocity = %v, want %v", got.VelocityBytesPerSec, tt.wantVelocity)
			}
			if got.Quality != tt.wantQuality {
				t.Errorf("quality = %q, want %q", got.Quality, tt.wantQuality)
			}
			if tt.wantTTESet != (got.TimeToThresholdSeconds != nil) {
				t.Fatalf("TTE set = %v, want %v", got.TimeToThresholdSeconds != nil, tt.wantTTESet)
			}
			if tt.wantTTESet && math.Abs(*got.TimeToThresholdSeconds-tt.wantTTE) > 1e-6 {
				t.Errorf("TTE = %v, want %v", *got.TimeToThresholdSeconds, tt.wantTTE)
			}
			if got.SampleCount != len(tt.samples) {
				t.Errorf("sample count = %d, want %d", got.SampleCount, len(tt.samples))
			}
		})
	}
}

// TestEstimateDeadReckoning covers the dead-reckoning projection: the
// estimate carries the last reading forward to now at the measured velocity,
// so the TTE and the level use where the Pod is now, not where the sensor
// last saw it.
//
// The plan's worked example for the Warning case said TTE ≈ 40s for a
// 900 MiB reading at 2 MiB/s; that arithmetic is wrong: (1024 − 1020) MiB /
// 2 MiB/s = 2s, which is Critical, not Warning. The Warning case below
// therefore starts at 820 MiB: projected 940 MiB, TTE (1024 − 940) / 2 =
// 42s, inside the Warning band (required 37.1146s, warning 47.1146s for a
// 1 GiB threshold on the dca1620 budget).
func TestEstimateDeadReckoning(t *testing.T) {
	const mib = int64(1 << 20)
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	at := func(seconds int) time.Time { return base.Add(time.Duration(seconds) * time.Second) }

	tests := []struct {
		name          string
		samples       []Sample
		threshold     int64
		now           time.Time
		maxAge        time.Duration
		wantVelocity  float64
		wantProjected int64
		wantTTE       float64
		wantTTESet    bool
		wantQuality   string
	}{
		{
			name:          "growing reading projects forward to now",
			samples:       []Sample{{at(0), 800 * mib}, {at(10), 820 * mib}},
			threshold:     1 << 30,
			now:           at(70),
			maxAge:        2 * time.Minute,
			wantVelocity:  2 * float64(mib),
			wantProjected: 940 * mib,
			wantTTE:       42,
			wantTTESet:    true,
			wantQuality:   QualityOK,
		},
		{
			name:          "projection crosses the threshold",
			samples:       []Sample{{at(0), 480 * mib}, {at(10), 580 * mib}},
			threshold:     1 << 30,
			now:           at(90),
			maxAge:        2 * time.Minute,
			wantVelocity:  10 * float64(mib),
			wantProjected: 1380 * mib,
			wantTTE:       0,
			wantTTESet:    true,
			wantQuality:   QualityOK,
		},
		{
			name:          "flat usage does not project",
			samples:       []Sample{{at(0), 8 * gib}, {at(10), 8 * gib}},
			threshold:     10 * gib,
			now:           at(10),
			maxAge:        2 * time.Minute,
			wantVelocity:  0,
			wantProjected: 8 * gib,
			wantQuality:   QualityOK,
		},
		{
			name:          "falling usage does not project",
			samples:       []Sample{{at(0), 9 * gib}, {at(10), 8 * gib}},
			threshold:     10 * gib,
			now:           at(10),
			maxAge:        2 * time.Minute,
			wantVelocity:  -float64(gib) / 10,
			wantProjected: 8 * gib,
			wantQuality:   QualityOK,
		},
		{
			name:          "future timestamp does not project backwards",
			samples:       []Sample{{at(0), 7 * gib}, {at(10), 8 * gib}},
			threshold:     10 * gib,
			now:           at(5),
			maxAge:        2 * time.Minute,
			wantVelocity:  float64(gib) / 10,
			wantProjected: 8 * gib,
			wantTTE:       20,
			wantTTESet:    true,
			wantQuality:   QualityOK,
		},
		{
			name:          "reading 60s old is current on a 90s sensor",
			samples:       []Sample{{at(0), 700 * mib}, {at(10), 800 * mib}},
			threshold:     1 << 30,
			now:           at(70),
			maxAge:        2 * time.Minute,
			wantVelocity:  10 * float64(mib),
			wantProjected: 1400 * mib,
			wantTTE:       0,
			wantTTESet:    true,
			wantQuality:   QualityOK,
		},
		{
			name:          "reading past the sensor refresh is stale",
			samples:       []Sample{{at(0), 700 * mib}, {at(10), 800 * mib}},
			threshold:     1 << 30,
			now:           at(160),
			maxAge:        2 * time.Minute,
			wantVelocity:  10 * float64(mib),
			wantProjected: 800 * mib,
			wantQuality:   QualityStale,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Estimate(tt.samples, tt.threshold, tt.now, tt.maxAge)

			if math.Abs(got.VelocityBytesPerSec-tt.wantVelocity) > 1e-6 {
				t.Errorf("velocity = %v, want %v", got.VelocityBytesPerSec, tt.wantVelocity)
			}
			if got.ProjectedUsageBytes != tt.wantProjected {
				t.Errorf("projected = %d, want %d", got.ProjectedUsageBytes, tt.wantProjected)
			}
			if got.Quality != tt.wantQuality {
				t.Errorf("quality = %q, want %q", got.Quality, tt.wantQuality)
			}
			if tt.wantTTESet != (got.TimeToThresholdSeconds != nil) {
				t.Fatalf("TTE set = %v, want %v", got.TimeToThresholdSeconds != nil, tt.wantTTESet)
			}
			if tt.wantTTESet && math.Abs(*got.TimeToThresholdSeconds-tt.wantTTE) > 1e-6 {
				t.Errorf("TTE = %v, want %v", *got.TimeToThresholdSeconds, tt.wantTTE)
			}
		})
	}
}

// dca1620Budget mirrors the controller's warningConfig (Pause 1ms, Cleanup 3s
// measured; Checkpoint 10s, Verify 5s, Buffer 10s, margin 10s estimates;
// Upload sized from the 8.9 ms/MiB measurement). For a 1 GiB threshold the
// required budget is 37.1146s and the warning band ends at 47.1146s.
func dca1620Budget(threshold int64) WarningConfig {
	return WarningConfig{
		Required: Required{
			Pause:      time.Millisecond,
			Checkpoint: 10 * time.Second,
			Upload:     UploadDuration(threshold),
			Verify:     5 * time.Second,
			Cleanup:    3 * time.Second,
			Buffer:     10 * time.Second,
		},
		DecisionMargin: 10 * time.Second,
	}
}

// TestDeadReckoningEscalatesLevel checks the whole decision path: the level
// is computed from the projected usage, so a Pod whose reading still looks
// safe escalates on where it is now.
func TestDeadReckoningEscalatesLevel(t *testing.T) {
	const mib = int64(1 << 20)
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	at := func(seconds int) time.Time { return base.Add(time.Duration(seconds) * time.Second) }
	cfg := dca1620Budget(1 << 30)

	t.Run("reading looks normal, projection warns", func(t *testing.T) {
		est := Estimate([]Sample{{at(0), 800 * mib}, {at(10), 820 * mib}}, 1<<30, at(70), 2*time.Minute)
		if est.TimeToThresholdSeconds == nil {
			t.Fatal("projected TTE must be set")
		}
		got := NextLevel(LevelNormal, Risk{
			UsageBytes:             est.ProjectedUsageBytes,
			ThresholdBytes:         1 << 30,
			TimeToThresholdSeconds: est.TimeToThresholdSeconds,
			Quality:                est.Quality,
		}, cfg)
		if got != LevelWarning {
			t.Errorf("level on projected usage = %s, want %s", got, LevelWarning)
		}
		// The reading alone gives TTE (1024 − 820) / 2 = 102s, past twice
		// the warning budget: without the projection this stays Normal.
		readingTTE := 102.0
		got = NextLevel(LevelNormal, Risk{
			UsageBytes:             820 * mib,
			ThresholdBytes:         1 << 30,
			TimeToThresholdSeconds: &readingTTE,
			Quality:                QualityOK,
		}, cfg)
		if got != LevelNormal {
			t.Errorf("level on reading alone = %s, want %s", got, LevelNormal)
		}
	})

	t.Run("projection past the threshold is critical", func(t *testing.T) {
		est := Estimate([]Sample{{at(0), 480 * mib}, {at(10), 580 * mib}}, 1<<30, at(90), 2*time.Minute)
		got := NextLevel(LevelNormal, Risk{
			UsageBytes:             est.ProjectedUsageBytes,
			ThresholdBytes:         1 << 30,
			TimeToThresholdSeconds: est.TimeToThresholdSeconds,
			Quality:                est.Quality,
		}, cfg)
		if got != LevelCritical {
			t.Errorf("level on projected usage = %s, want %s", got, LevelCritical)
		}
	})
}

// TestReplaySyntheticFill replays a synthetic fill sample by sample. The flat
// tail is long enough to empty the six-interval window, so the shipped
// estimator must report no TTE once the growth has left the window.
func TestReplaySyntheticFill(t *testing.T) {
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	step := 10 * time.Second
	threshold := int64(1 << 30)
	usage := []int64{0, 100 << 20, 200 << 20, 300 << 20, 300 << 20, 300 << 20, 300 << 20, 300 << 20, 300 << 20, 300 << 20}

	previousTTE := math.Inf(1)
	for i := 1; i < len(usage); i++ {
		samples := make([]Sample, i+1)
		for j := range samples {
			samples[j] = Sample{Time: base.Add(time.Duration(j) * step), UsedBytes: usage[j]}
		}
		now := samples[len(samples)-1].Time
		est := Estimate(samples, threshold, now, 30*time.Second)

		if est.Quality != QualityOK {
			t.Fatalf("sample %d: quality = %q, want %q", i, est.Quality, QualityOK)
		}
		if i <= 3 {
			if est.TimeToThresholdSeconds == nil {
				t.Fatalf("sample %d: filling trace must have a TTE", i)
			}
			if *est.TimeToThresholdSeconds >= previousTTE {
				t.Errorf("sample %d: TTE %v did not fall from %v", i, *est.TimeToThresholdSeconds, previousTTE)
			}
			previousTTE = *est.TimeToThresholdSeconds
		}
		if i == len(usage)-1 && est.TimeToThresholdSeconds != nil {
			t.Errorf("flat tail must have no TTE, got %v", *est.TimeToThresholdSeconds)
		}
	}
}
