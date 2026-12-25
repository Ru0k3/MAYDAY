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
			// Section 6 gives this worked example.
			// Usage grows from 2 GiB to 3 GiB in 10s.
			// The threshold is 10 GiB.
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
			got := Estimate(tt.samples, tt.threshold, tt.now, tt.maxAge, tt.maxAge)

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

// TestEstimateDeadReckoning covers dead-reckoning projection.
// The estimate carries the last reading forward to now.
// It uses the measured velocity.
// Thus TTE and level use current Pod usage.
// They do not use the last sensor reading point.
//
// The plan worked example gave TTE ≈ 40s for Warning.
// It used a 900 MiB reading at 2 MiB/s.
// That arithmetic is wrong.
// (1024 − 1020) MiB / 2 MiB/s = 2s.
// That result is Critical, not Warning.
// Thus the Warning case below starts at 820 MiB.
// Projection gives 940 MiB.
// TTE is (1024 − 940) / 2 = 42s.
// This TTE sits in the Warning band.
// For a 1 GiB threshold, required is 37.1146s.
// Warning ends at 47.1146s on the dca1620 budget.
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
			got := Estimate(tt.samples, tt.threshold, tt.now, tt.maxAge, tt.maxAge)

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

// TestEstimateValueAge covers the v2 age definition.
// Projection age starts at the last value change.
// It does not start at the last fetch.
// Age caps at one sensor refresh.
// The series ramps, then freezes.
// Values are 0, 10, 20, 30, 30, 30, 30 MiB.
// Times run from t=0 to t=60s.
// The value last changes at t=30s.
// Thus age at now equals now-30s.
// Fetch age equals now-60s.
// The two clocks disagree.
// This difference separates v2 from v1.
// At now=90s, v1 projects 45 MiB.
// v2 projects 60 MiB.
// Velocity uses the v3 step rate.
// The ramp ran at 1 MiB/s.
// Each step gave 10 MiB in 10s.
// Regression over seven samples dilutes the rate to 0.5 MiB/s.
// It averages the ramp with the flat tail.
// The step rate recovers the true ramp rate.
// It holds that rate.
func TestEstimateValueAge(t *testing.T) {
	const mib = int64(1 << 20)
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	at := func(seconds int) time.Time { return base.Add(time.Duration(seconds) * time.Second) }
	frozen := []Sample{
		{at(0), 0}, {at(10), 10 * mib}, {at(20), 20 * mib}, {at(30), 30 * mib},
		{at(40), 30 * mib}, {at(50), 30 * mib}, {at(60), 30 * mib},
	}

	tests := []struct {
		name          string
		samples       []Sample
		now           time.Time
		maxAge        time.Duration
		cap           time.Duration
		wantVelocity  float64
		wantProjected int64
		wantTTE       float64
		wantTTESet    bool
		wantQuality   string
		wantAge       float64
	}{
		{
			name:          "frozen value ages from its last change",
			samples:       frozen,
			now:           at(90),
			maxAge:        2 * time.Minute,
			cap:           90 * time.Second,
			wantVelocity:  1.0 * float64(mib),
			wantProjected: 90 * mib,
			wantTTE:       934,
			wantTTESet:    true,
			wantQuality:   QualityOK,
			wantAge:       60,
		},
		{
			name:          "projection age caps at one sensor refresh",
			samples:       frozen,
			now:           at(200),
			maxAge:        5 * time.Minute,
			cap:           90 * time.Second,
			wantVelocity:  1.0 * float64(mib),
			wantProjected: 120 * mib,
			wantTTE:       904,
			wantTTESet:    true,
			wantQuality:   QualityOK,
			wantAge:       90,
		},
		{
			name:          "value older than the stale limit is stale",
			samples:       frozen,
			now:           at(400),
			maxAge:        2 * time.Minute,
			cap:           90 * time.Second,
			wantVelocity:  1.0 * float64(mib),
			wantProjected: 30 * mib,
			wantQuality:   QualityStale,
		},
		{
			name:          "value never changed ages from the first sample",
			samples:       []Sample{{at(0), 500 * mib}, {at(10), 500 * mib}, {at(20), 500 * mib}},
			now:           at(70),
			maxAge:        2 * time.Minute,
			cap:           90 * time.Second,
			wantProjected: 500 * mib,
			wantQuality:   QualityOK,
			wantAge:       70,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Estimate(tt.samples, 1<<30, tt.now, tt.maxAge, tt.cap)

			if math.Abs(got.VelocityBytesPerSec-tt.wantVelocity) > 1e-6 {
				t.Errorf("velocity = %v, want %v", got.VelocityBytesPerSec, tt.wantVelocity)
			}
			if got.ProjectedUsageBytes != tt.wantProjected {
				t.Errorf("projected = %d, want %d", got.ProjectedUsageBytes, tt.wantProjected)
			}
			if got.Quality != tt.wantQuality {
				t.Errorf("quality = %q, want %q", got.Quality, tt.wantQuality)
			}
			if math.Abs(got.ProjectionAgeSeconds-tt.wantAge) > 1e-9 {
				t.Errorf("projection age = %v, want %v", got.ProjectionAgeSeconds, tt.wantAge)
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

// dca1620Threshold gives the 1 GiB limit for the dca1620 budget mirror.
const dca1620Threshold = 1 << 30

// dca1620Budget mirrors controller warningConfig.
// Pause is 1ms and Cleanup is a measured 3s.
// Checkpoint 10s, Verify 5s, Buffer 10s, and margin 10s are estimates.
// Upload uses the 8.9 ms/MiB measurement.
// For a 1 GiB threshold, required equals 37.1146s.
// The warning band ends at 47.1146s.
func dca1620Budget() WarningConfig {
	return WarningConfig{
		Required: Required{
			Pause:      time.Millisecond,
			Checkpoint: 10 * time.Second,
			Upload:     UploadDuration(dca1620Threshold),
			Verify:     5 * time.Second,
			Cleanup:    3 * time.Second,
			Buffer:     10 * time.Second,
		},
		DecisionMargin: 10 * time.Second,
	}
}

// TestDeadReckoningEscalatesLevel checks the full decision path.
// The code computes level from projected usage.
// Thus a safe-looking Pod reading can still escalate.
// Escalation uses current Pod usage.
func TestDeadReckoningEscalatesLevel(t *testing.T) {
	const mib = int64(1 << 20)
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	at := func(seconds int) time.Time { return base.Add(time.Duration(seconds) * time.Second) }
	cfg := dca1620Budget()

	t.Run("reading looks normal, projection warns", func(t *testing.T) {
		est := Estimate([]Sample{{at(0), 800 * mib}, {at(10), 820 * mib}}, 1<<30, at(70), 2*time.Minute, 2*time.Minute)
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
		// The reading alone gives TTE (1024 − 820) / 2 = 102s.
		// This TTE passes twice the warning budget.
		// Without projection, the level stays Normal.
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
		est := Estimate([]Sample{{at(0), 480 * mib}, {at(10), 580 * mib}}, 1<<30, at(90), 2*time.Minute, 2*time.Minute)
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

// TestSustainedFillProjectionBridgesWarning replays the v2 live-run failure
// shape.
// It uses sustained fill, not one step.
// The value steps each 90s at a steady 2 MiB/s.
// 90s is the sensor refresh.
// Polls occur each 5s.
// At t=150s, the reading is 824 MiB.
// The threshold is 1 GiB.
// Reading TTE is 100s, so the level is Normal.
// Projection uses 60s age at the held 2 MiB/s step rate.
// It reaches 944 MiB and TTE 40s.
// This TTE sits in the Warning band.
// The v2 window slope is zero here.
// The newest 30s stay flat.
// Without the step rate, the level stays Normal.
// v3 closes that exact gap.
func TestSustainedFillProjectionBridgesWarning(t *testing.T) {
	const mib = int64(1 << 20)
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	threshold := int64(1 << 30)
	cfg := dca1620Budget()

	// Polls occur each 5s from t=-90s to t=150s.
	// The value steps 180 MiB each 90s.
	// It is 464 MiB until t=0.
	// It is 644 MiB until t=90.
	// It is 824 MiB after t=90.
	var samples []Sample
	for s := -90; s <= 150; s += 5 {
		used := 464 * mib
		if s >= 0 {
			used = 644 * mib
		}
		if s >= 90 {
			used = 824 * mib
		}
		samples = append(samples, Sample{Time: base.Add(time.Duration(s) * time.Second), UsedBytes: used})
	}
	now := base.Add(150 * time.Second)
	est := Estimate(samples, threshold, now, 2*time.Minute, 90*time.Second)

	if math.Abs(est.VelocityBytesPerSec-2*float64(mib)) > 1e-6 {
		t.Fatalf("velocity = %v, want the held 2 MiB/s step rate", est.VelocityBytesPerSec)
	}
	if est.ProjectedUsageBytes != 944*mib {
		t.Fatalf("projected = %d, want %d", est.ProjectedUsageBytes, 944*mib)
	}
	if est.TimeToThresholdSeconds == nil || math.Abs(*est.TimeToThresholdSeconds-40) > 1e-6 {
		t.Fatalf("projected TTE = %v, want 40", est.TimeToThresholdSeconds)
	}
	if est.Quality != QualityOK {
		t.Fatalf("quality = %q, want ok", est.Quality)
	}
	if math.Abs(est.ProjectionAgeSeconds-60) > 1e-9 {
		t.Fatalf("projection age = %v, want 60", est.ProjectionAgeSeconds)
	}

	// Projection gives Warning.
	// The reading alone gives Normal.
	// Reading TTE is 100s.
	// It passes twice the 47.11s warning budget.
	got := NextLevel(LevelNormal, Risk{
		UsageBytes:             est.ProjectedUsageBytes,
		ThresholdBytes:         threshold,
		TimeToThresholdSeconds: est.TimeToThresholdSeconds,
		Quality:                est.Quality,
	}, cfg)
	if got != LevelWarning {
		t.Errorf("level on projected usage = %s, want %s", got, LevelWarning)
	}
	readingTTE := 100.0
	got = NextLevel(LevelNormal, Risk{
		UsageBytes:             824 * mib,
		ThresholdBytes:         threshold,
		TimeToThresholdSeconds: &readingTTE,
		Quality:                QualityOK,
	}, cfg)
	if got != LevelNormal {
		t.Errorf("level on reading alone = %s, want %s", got, LevelNormal)
	}

	// The v2 window slope is zero on these samples.
	// The newest 30s stay flat.
	// Without the step rate, no TTE exists.
	// No Warning occurs.
	regression := EstimateWith(AlgorithmRegression, samples, threshold, now, 2*time.Minute, 90*time.Second)
	if regression.VelocityBytesPerSec != 0 {
		t.Errorf("regression-only velocity = %v, want 0 (flat 30s window)", regression.VelocityBytesPerSec)
	}
	if regression.TimeToThresholdSeconds != nil {
		t.Errorf("regression-only TTE = %v, want unknown", *regression.TimeToThresholdSeconds)
	}
}

// TestBurstIsSensorStep locks the v4/v5 rule directly.
// A newest jump near the step-rate prediction is a sensor step.
// Prediction time starts at the previous change.
// Three changes occur at 1 MiB/s, 90s apart.
// They predict a 90 MiB jump.
// A 90 MiB jump is a step.
// Exactly 2x, or 180 MiB, is still a step.
// Just above 2x is a burst.
// With two changes, the first observed value gives the prior rate.
// The rate ends at the first change.
// It uses one sensor refresh (v5).
// The same 90 MiB jump is a step.
// A 190 MiB jump is a burst.
// The refresh denominator matters.
// A first sample can fall 5s before a refresh.
// Raw first-sample-to-change time reads 90 MiB as 18 MiB/s.
// That rate lets a 340 MiB burst pass as a step.
// Refresh division gives 1 MiB/s.
// Then the burst stands.
// With fewer than two changes, no prior rate exists.
// Without a refresh, no prior rate exists.
// Then the burst stands.
// A falling prior rate also gives no established fill rate.
func TestBurstIsSensorStep(t *testing.T) {
	const mib = int64(1 << 20)
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	at := func(seconds int) time.Time { return base.Add(time.Duration(seconds) * time.Second) }

	tests := []struct {
		name    string
		samples []Sample
		refresh time.Duration
		want    bool
	}{
		{
			name:    "jump at the predicted size is a sensor step",
			samples: []Sample{{at(0), 100 * mib}, {at(90), 190 * mib}, {at(180), 280 * mib}, {at(270), 370 * mib}},
			refresh: 90 * time.Second,
			want:    true,
		},
		{
			name:    "jump at exactly twice the predicted size is still a step",
			samples: []Sample{{at(0), 100 * mib}, {at(90), 190 * mib}, {at(180), 280 * mib}, {at(270), 460 * mib}},
			refresh: 90 * time.Second,
			want:    true,
		},
		{
			name:    "jump just above twice the predicted size is a burst",
			samples: []Sample{{at(0), 100 * mib}, {at(90), 190 * mib}, {at(180), 280 * mib}, {at(270), 461 * mib}},
			refresh: 90 * time.Second,
			want:    false,
		},
		{
			name:    "two changes, jump at the predicted size is a sensor step",
			samples: []Sample{{at(0), 100 * mib}, {at(90), 190 * mib}, {at(180), 280 * mib}},
			refresh: 90 * time.Second,
			want:    true,
		},
		{
			name:    "two changes, jump just above twice the predicted size is a burst",
			samples: []Sample{{at(0), 100 * mib}, {at(90), 190 * mib}, {at(180), 380 * mib}},
			refresh: 90 * time.Second,
			want:    false,
		},
		{
			name:    "two changes, first sample 5s before a refresh, steady jump is a step",
			samples: []Sample{{at(0), 100 * mib}, {at(5), 190 * mib}, {at(95), 280 * mib}},
			refresh: 90 * time.Second,
			want:    true,
		},
		{
			name:    "two changes, first sample 5s before a refresh, burst still stands",
			samples: []Sample{{at(0), 100 * mib}, {at(5), 190 * mib}, {at(95), 530 * mib}},
			refresh: 90 * time.Second,
			want:    false,
		},
		{
			name:    "two changes, no refresh leaves the burst standing",
			samples: []Sample{{at(0), 100 * mib}, {at(90), 190 * mib}, {at(180), 280 * mib}},
			refresh: 0,
			want:    false,
		},
		{
			name:    "two changes, falling first jump leaves the burst standing",
			samples: []Sample{{at(0), 300 * mib}, {at(90), 200 * mib}, {at(180), 250 * mib}},
			refresh: 90 * time.Second,
			want:    false,
		},
		{
			name:    "fewer than two changes leaves the burst standing",
			samples: []Sample{{at(0), 100 * mib}, {at(90), 190 * mib}},
			refresh: 90 * time.Second,
			want:    false,
		},
		{
			name:    "falling prior rate is no established fill rate",
			samples: []Sample{{at(0), 300 * mib}, {at(90), 200 * mib}, {at(180), 100 * mib}, {at(270), 500 * mib}},
			refresh: 90 * time.Second,
			want:    false,
		},
		{
			name:    "no jump on the latest sample is not a sensor step",
			samples: []Sample{{at(0), 100 * mib}, {at(90), 190 * mib}, {at(180), 280 * mib}, {at(185), 280 * mib}},
			refresh: 90 * time.Second,
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := burstIsSensorStep(tt.samples, tt.refresh); got != tt.want {
				t.Errorf("burstIsSensorStep = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestSustainedFillSensorStepDoesNotBurst replays the v3 live-run failure
// shape.
// It includes jump history.
// Fill stays at 1 MiB/s.
// The value steps 90 MiB each 90s.
// Polls occur each 5s.
// Prefill is 620 MiB.
// At the t=270s step poll, the jump is the third change.
// Thus jump history exists.
// The prior step rate is 1 MiB/s.
// The predicted jump is 90 MiB.
// The actual jump is 90 MiB.
// Thus the jump is a sensor step.
// The burst check must not fire.
// Without v4, burst rate equals 90 MiB / 5s = 18 MiB/s.
// TTE falls to ~7s.
// The level skips straight to Critical.
// v6 also caps the slope.
// Regression slope is ~1.93 MiB/s, with TTE ~69s and Notice.
// This slope shows the same inflation, only smaller.
// Thus velocity equals the step rate, 1 MiB/s.
// TTE is 134s, so the level is Normal.
// At t=360s, 90s pass after the last change.
// The held step rate projects 890 MiB to 980 MiB.
// TTE is 44s.
// Projection gives Warning.
// Reading TTE stays 134s and Normal.
// The v3 test covers the quiet-poll crossing.
// This test locks the jump poll.
// v4 changes the answer there.
// v6 changes it again.
func TestSustainedFillSensorStepDoesNotBurst(t *testing.T) {
	const mib = int64(1 << 20)
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	threshold := int64(1 << 30)
	cfg := dca1620Budget()

	series := func(end int) []Sample {
		var samples []Sample
		for s := 0; s <= end; s += 5 {
			used := 620 * mib
			if s >= 90 {
				used = 710 * mib
			}
			if s >= 180 {
				used = 800 * mib
			}
			if s >= 270 {
				used = 890 * mib
			}
			samples = append(samples, Sample{Time: base.Add(time.Duration(s) * time.Second), UsedBytes: used})
		}
		return samples
	}

	// At the step poll, velocity must equal the step rate.
	// It must not equal the regression slope.
	// The jump is a sensor step.
	// Thus v6 caps slope at the 1 MiB/s step rate.
	// The step rate is the true rate.
	// TTE is 134s, so the level is Normal.
	jump := series(270)
	now := base.Add(270 * time.Second)
	est := Estimate(jump, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(est.VelocityBytesPerSec-1.0*float64(mib)) > 1e-6 {
		t.Errorf("velocity = %v, want the 1 MiB/s step rate (slope capped)", est.VelocityBytesPerSec)
	}
	if est.VelocityBytesPerSec >= 18*float64(mib) {
		t.Errorf("velocity = %v, must stay below the 18 MiB/s burst rate", est.VelocityBytesPerSec)
	}
	if est.TimeToThresholdSeconds == nil {
		t.Errorf("TTE must be set")
	} else if math.Abs(*est.TimeToThresholdSeconds-134) > 0.01 {
		t.Errorf("TTE = %v, want 134s", *est.TimeToThresholdSeconds)
	}
	if got := NextLevel(LevelNormal, Risk{UsageBytes: est.ProjectedUsageBytes, ThresholdBytes: threshold, TimeToThresholdSeconds: est.TimeToThresholdSeconds, Quality: est.Quality}, cfg); got != LevelNormal {
		t.Errorf("level at the step poll = %s, want %s", got, LevelNormal)
	}
	// Contrast: v5 kept the regression slope here.
	// It was ~1.93 MiB/s, with TTE ~69s and Notice.
	// v6 caps that inflation.
	regression := EstimateWith(AlgorithmRegression, jump, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(regression.VelocityBytesPerSec-27.0/14.0*float64(mib)) > 1e-6 {
		t.Errorf("regression-only velocity = %v, want ~1.93 MiB/s", regression.VelocityBytesPerSec)
	}
	// Contrast: the unmodified harness burst check reads 18 MiB/s.
	// v4 suppresses that result.
	burstOnly := EstimateWithBurst(AlgorithmRegression, jump, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(burstOnly.VelocityBytesPerSec-18*float64(mib)) > 1e-6 {
		t.Errorf("harness burst velocity = %v, want 18 MiB/s", burstOnly.VelocityBytesPerSec)
	}

	// At 90s after the last change, the held step rate projects Warning.
	// The reading alone stays Normal.
	quiet := series(360)
	now = base.Add(360 * time.Second)
	est = Estimate(quiet, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(est.VelocityBytesPerSec-1.0*float64(mib)) > 1e-6 {
		t.Errorf("velocity = %v, want the held 1 MiB/s step rate", est.VelocityBytesPerSec)
	}
	if est.ProjectedUsageBytes != 980*mib {
		t.Errorf("projected = %d, want %d", est.ProjectedUsageBytes, 980*mib)
	}
	if est.TimeToThresholdSeconds == nil || math.Abs(*est.TimeToThresholdSeconds-44) > 1e-6 {
		t.Errorf("projected TTE = %v, want 44", est.TimeToThresholdSeconds)
	}
	if got := NextLevel(LevelNormal, Risk{UsageBytes: est.ProjectedUsageBytes, ThresholdBytes: threshold, TimeToThresholdSeconds: est.TimeToThresholdSeconds, Quality: est.Quality}, cfg); got != LevelWarning {
		t.Errorf("level on projected usage = %s, want %s", got, LevelWarning)
	}
	readingTTE := 134.0
	if got := NextLevel(LevelNormal, Risk{UsageBytes: 890 * mib, ThresholdBytes: threshold, TimeToThresholdSeconds: &readingTTE, Quality: QualityOK}, cfg); got != LevelNormal {
		t.Errorf("level on reading alone = %s, want %s", got, LevelNormal)
	}
}

// TestSustainedFillSecondJumpDoesNotBurst replays the v4 live-run failure
// shape.
// It moves the failure one change earlier.
// Fill stays at 1 MiB/s.
// The value steps 90 MiB each 90s.
// Polls occur each 5s.
// Prefill is 620 MiB.
// At the t=180s step poll, only two changes exist.
// Thus v4 keeps the burst.
// Burst rate equals 90 MiB / 5s = 18 MiB/s.
// TTE falls to ~12s.
// The level skips straight to Critical.
// With v5, the first observed value gives the prior rate.
// The rate ends at the first change.
// It uses one refresh and equals 1 MiB/s.
// The predicted jump is 180 MiB.
// The actual jump is 90 MiB.
// Thus the jump is a sensor step.
// The burst check must not fire.
// v6 also caps the slope.
// Velocity equals the 1 MiB/s step rate.
// TTE is 224s, so the level is Normal.
// Regression slope is ~1.93 MiB/s, with TTE ~116s.
// v5 kept that slope.
// At t=360s, 90s pass after the last change.
// The held step rate projects 890 MiB to 980 MiB.
// TTE is 44s.
// Projection gives Warning.
// Reading TTE stays 134s and Normal.
// The v4 test covers the t=270s step poll.
// It also covers the t=360s crossing.
// This test locks the earlier jump poll.
// v5 changes the answer there.
// v6 changes it again.
func TestSustainedFillSecondJumpDoesNotBurst(t *testing.T) {
	const mib = int64(1 << 20)
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	threshold := int64(1 << 30)
	cfg := dca1620Budget()

	series := func(end int) []Sample {
		var samples []Sample
		for s := 0; s <= end; s += 5 {
			used := 620 * mib
			if s >= 90 {
				used = 710 * mib
			}
			if s >= 180 {
				used = 800 * mib
			}
			if s >= 270 {
				used = 890 * mib
			}
			samples = append(samples, Sample{Time: base.Add(time.Duration(s) * time.Second), UsedBytes: used})
		}
		return samples
	}

	// At the second step poll, velocity must equal the step rate.
	// It must not equal the regression slope.
	// With two changes, v5 suppresses the burst.
	// v6 caps slope at the 1 MiB/s step rate.
	// TTE is 224s, so the level is Normal.
	jump := series(180)
	now := base.Add(180 * time.Second)
	est := Estimate(jump, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(est.VelocityBytesPerSec-1.0*float64(mib)) > 1e-6 {
		t.Errorf("velocity = %v, want the 1 MiB/s step rate (slope capped)", est.VelocityBytesPerSec)
	}
	if est.VelocityBytesPerSec >= 18*float64(mib) {
		t.Errorf("velocity = %v, must stay below the 18 MiB/s burst rate", est.VelocityBytesPerSec)
	}
	if est.TimeToThresholdSeconds == nil {
		t.Errorf("TTE must be set")
	} else if math.Abs(*est.TimeToThresholdSeconds-224) > 0.01 {
		t.Errorf("TTE = %v, want 224s", *est.TimeToThresholdSeconds)
	}
	if got := NextLevel(LevelNormal, Risk{UsageBytes: est.ProjectedUsageBytes, ThresholdBytes: threshold, TimeToThresholdSeconds: est.TimeToThresholdSeconds, Quality: est.Quality}, cfg); got != LevelNormal {
		t.Errorf("level at the second step poll = %s, want %s", got, LevelNormal)
	}
	// Contrast: v5 kept the regression slope here.
	// It was ~1.93 MiB/s, with TTE ~116s.
	// v6 caps that inflation.
	regression := EstimateWith(AlgorithmRegression, jump, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(regression.VelocityBytesPerSec-27.0/14.0*float64(mib)) > 1e-6 {
		t.Errorf("regression-only velocity = %v, want ~1.93 MiB/s", regression.VelocityBytesPerSec)
	}
	// Contrast: the unmodified harness burst check reads 18 MiB/s.
	// v5 suppresses that result.
	burstOnly := EstimateWithBurst(AlgorithmRegression, jump, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(burstOnly.VelocityBytesPerSec-18*float64(mib)) > 1e-6 {
		t.Errorf("harness burst velocity = %v, want 18 MiB/s", burstOnly.VelocityBytesPerSec)
	}

	// At 90s after the last change, the held step rate projects Warning.
	// The reading alone stays Normal.
	quiet := series(360)
	now = base.Add(360 * time.Second)
	est = Estimate(quiet, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(est.VelocityBytesPerSec-1.0*float64(mib)) > 1e-6 {
		t.Errorf("velocity = %v, want the held 1 MiB/s step rate", est.VelocityBytesPerSec)
	}
	if est.ProjectedUsageBytes != 980*mib {
		t.Errorf("projected = %d, want %d", est.ProjectedUsageBytes, 980*mib)
	}
	if est.TimeToThresholdSeconds == nil || math.Abs(*est.TimeToThresholdSeconds-44) > 1e-6 {
		t.Errorf("projected TTE = %v, want 44", est.TimeToThresholdSeconds)
	}
	if got := NextLevel(LevelNormal, Risk{UsageBytes: est.ProjectedUsageBytes, ThresholdBytes: threshold, TimeToThresholdSeconds: est.TimeToThresholdSeconds, Quality: est.Quality}, cfg); got != LevelWarning {
		t.Errorf("level on projected usage = %s, want %s", got, LevelWarning)
	}
	readingTTE := 134.0
	if got := NextLevel(LevelNormal, Risk{UsageBytes: 890 * mib, ThresholdBytes: threshold, TimeToThresholdSeconds: &readingTTE, Quality: QualityOK}, cfg); got != LevelNormal {
		t.Errorf("level on reading alone = %s, want %s", got, LevelNormal)
	}
}

// TestV4LiveRunSecondJumpDoesNotBurst replays the v4 InstaBox live run.
// It uses the exact live numbers.
// Manager is v18, limit is 1 GiB, and poll is 5s.
// Prefill is 100 MiB.
// Fill is 0.85 MiB/s.
// The first sample is 130,105,344 B.
// Jump 1 at t=86s reaches 215,826,432 B.
// Jump 2 at t=187s reaches 301,547,520 B.
// Each jump adds 85,721,088 B.
// The 5s polls see changes at t=90s and t=190s.
// At jump 2, only two changes exist.
// Thus v4 kept the burst.
// Velocity was 17.1 MB/s and TTE was 44.38s.
// The burst gave Warning.
// It sat 2.7s below the line.
// The step rate gave reading TTE ~900s.
// It gave projected TTE ~867s.
// Both values gave Normal.
// With v5, the first jump gives the prior rate.
// It uses one refresh: 85,721,088 B / 90s.
// The predicted jump is about 192 MB.
// The actual jump is 85,721,088 B.
// Thus the jump is a sensor step.
// The code suppresses the burst.
// v6 also caps the slope.
// Velocity equals the step rate.
// The step rate is 85,721,088 B over 100s on the poll grid.
// It equals 857,210.88 B/s.
// TTE is ~900.82s, so the level is Normal.
// v5 kept the regression slope instead.
// At 90s later, the held step rate carries projection forward.
func TestV4LiveRunSecondJumpDoesNotBurst(t *testing.T) {
	base := time.Date(2026, 12, 9, 3, 39, 8, 0, time.UTC)
	threshold := int64(1 << 30)
	cfg := dca1620Budget()

	series := func(end int) []Sample {
		var samples []Sample
		for s := 0; s <= end; s += 5 {
			used := int64(130105344)
			if s >= 86 {
				used = 215826432
			}
			if s >= 187 {
				used = 301547520
			}
			samples = append(samples, Sample{Time: base.Add(time.Duration(s) * time.Second), UsedBytes: used})
		}
		return samples
	}

	jump := series(190)
	now := base.Add(190 * time.Second)
	est := Estimate(jump, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(est.VelocityBytesPerSec-857210.88) > 1e-6 {
		t.Errorf("velocity = %v, want the 857,210.88 B/s step rate (slope capped)", est.VelocityBytesPerSec)
	}
	if est.VelocityBytesPerSec >= 17144217.6 {
		t.Errorf("velocity = %v, must stay below the 17.1 MB/s burst rate", est.VelocityBytesPerSec)
	}
	if est.TimeToThresholdSeconds == nil {
		t.Errorf("TTE must be set")
	} else if math.Abs(*est.TimeToThresholdSeconds-900.82) > 0.05 {
		t.Errorf("TTE = %v, want ~900.82s", *est.TimeToThresholdSeconds)
	}
	if got := NextLevel(LevelNormal, Risk{UsageBytes: est.ProjectedUsageBytes, ThresholdBytes: threshold, TimeToThresholdSeconds: est.TimeToThresholdSeconds, Quality: est.Quality}, cfg); got != LevelNormal {
		t.Errorf("level at the second step poll = %s, want %s", got, LevelNormal)
	}
	// Contrast: v5 kept the regression slope here, ~1.84 MB/s.
	// v6 caps that inflation.
	regression := EstimateWith(AlgorithmRegression, jump, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(regression.VelocityBytesPerSec-1836880.4571428571) > 1e-6 {
		t.Errorf("regression-only velocity = %v, want ~1.84 MB/s", regression.VelocityBytesPerSec)
	}

	// At 90s after the second change, the held step rate carries projection
	// forward.
	// The step rate uses 85,721,088 B over 100s.
	// The 5s polls see changes at t=90s and t=190s.
	// The reading alone gives Normal.
	// now is 277s and sits off the poll grid.
	// Thus value age is 87s.
	quiet := series(277)
	now = base.Add(277 * time.Second)
	est = Estimate(quiet, threshold, now, 2*time.Minute, 90*time.Second)
	if est.ProjectedUsageBytes != 376124866 {
		t.Errorf("projected = %d, want %d", est.ProjectedUsageBytes, 376124866)
	}
	if est.TimeToThresholdSeconds == nil || math.Abs(*est.TimeToThresholdSeconds-813.82) > 0.05 {
		t.Errorf("projected TTE = %v, want ~813.82s", *est.TimeToThresholdSeconds)
	}
	if got := NextLevel(LevelNormal, Risk{UsageBytes: est.ProjectedUsageBytes, ThresholdBytes: threshold, TimeToThresholdSeconds: est.TimeToThresholdSeconds, Quality: est.Quality}, cfg); got != LevelNormal {
		t.Errorf("level on projected usage = %s, want %s", got, LevelNormal)
	}
}

// TestSlopeDoesNotCollapseTTEAfterStep replays the v5 live-run failure shape.
// The slope causes this failure.
// Fill stays at 1 MiB/s.
// The value steps 90 MiB each 90s.
// Polls occur each 5s.
// Prefill is 620 MiB.
// The t=270s step takes the value to 890 MiB.
// On v5, regression slope reads the step as a ramp.
// It rises as the step moves through the 30s window.
// It gives 1.93 MiB/s at the jump poll.
// It gives 3.21 MiB/s one poll later.
// It gives 3.86 MiB/s two polls later.
// Thus TTE falls from 69.48s to 36.69s to 24.74s in 10s.
// The level moves from Notice straight to Critical.
// It skips Warning.
// Reading TTE stays 134s and Normal throughout.
// With v6, the 1 MiB/s step rate governs from the jump poll.
// Velocity stays 1 MiB/s.
// TTE moves down through 134s, 129s, and 124s as age grows.
// Level stays Normal.
// At t=360s, 90s pass after the last change.
// The held step rate projects 890 MiB to 980 MiB.
// TTE is 44s.
// Projection gives Warning.
// Reading TTE stays 134s and Normal.
// This test locks the jump poll and two later polls.
// v6 changes the answer at those polls.
func TestSlopeDoesNotCollapseTTEAfterStep(t *testing.T) {
	const mib = int64(1 << 20)
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	threshold := int64(1 << 30)
	cfg := dca1620Budget()

	series := func(end int) []Sample {
		var samples []Sample
		for s := 0; s <= end; s += 5 {
			used := 620 * mib
			if s >= 90 {
				used = 710 * mib
			}
			if s >= 180 {
				used = 800 * mib
			}
			if s >= 270 {
				used = 890 * mib
			}
			samples = append(samples, Sample{Time: base.Add(time.Duration(s) * time.Second), UsedBytes: used})
		}
		return samples
	}

	// At the jump poll and two later polls, velocity must equal 1 MiB/s.
	// That value is the step rate.
	// Level must stay Normal.
	// The slope must not collapse TTE in the window.
	// The step moves through that window.
	for _, tc := range []struct {
		end      int
		wantTTE  float64
		wantProj int64
	}{
		{270, 134, 890 * mib},
		{275, 129, 895 * mib},
		{280, 124, 900 * mib},
	} {
		now := base.Add(time.Duration(tc.end) * time.Second)
		est := Estimate(series(tc.end), threshold, now, 2*time.Minute, 90*time.Second)
		if math.Abs(est.VelocityBytesPerSec-1.0*float64(mib)) > 1e-6 {
			t.Errorf("t=%ds: velocity = %v, want the 1 MiB/s step rate (slope capped)", tc.end, est.VelocityBytesPerSec)
		}
		if est.ProjectedUsageBytes != tc.wantProj {
			t.Errorf("t=%ds: projected = %d, want %d", tc.end, est.ProjectedUsageBytes, tc.wantProj)
		}
		if est.TimeToThresholdSeconds == nil {
			t.Errorf("t=%ds: TTE must be set", tc.end)
		} else if math.Abs(*est.TimeToThresholdSeconds-tc.wantTTE) > 0.01 {
			t.Errorf("t=%ds: TTE = %v, want %v", tc.end, *est.TimeToThresholdSeconds, tc.wantTTE)
		}
		if got := NextLevel(LevelNormal, Risk{UsageBytes: est.ProjectedUsageBytes, ThresholdBytes: threshold, TimeToThresholdSeconds: est.TimeToThresholdSeconds, Quality: est.Quality}, cfg); got != LevelNormal {
			t.Errorf("t=%ds: level = %s, want %s", tc.end, got, LevelNormal)
		}
	}
	// Contrast: v5 regression slope is ~1.93 MiB/s at the jump poll.
	// It rises to ~3.86 MiB/s two polls later.
	// v6 caps that inflation.
	regression := EstimateWith(AlgorithmRegression, series(270), threshold, base.Add(270*time.Second), 2*time.Minute, 90*time.Second)
	if math.Abs(regression.VelocityBytesPerSec-27.0/14.0*float64(mib)) > 1e-6 {
		t.Errorf("regression-only velocity at the jump poll = %v, want ~1.93 MiB/s", regression.VelocityBytesPerSec)
	}
	regression = EstimateWith(AlgorithmRegression, series(280), threshold, base.Add(280*time.Second), 2*time.Minute, 90*time.Second)
	if math.Abs(regression.VelocityBytesPerSec-27.0/7.0*float64(mib)) > 1e-6 {
		t.Errorf("regression-only velocity two polls later = %v, want ~3.86 MiB/s", regression.VelocityBytesPerSec)
	}

	// At 90s after the last change, the held step rate projects Warning.
	// The reading alone stays Normal.
	quiet := series(360)
	now := base.Add(360 * time.Second)
	est := Estimate(quiet, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(est.VelocityBytesPerSec-1.0*float64(mib)) > 1e-6 {
		t.Errorf("velocity = %v, want the held 1 MiB/s step rate", est.VelocityBytesPerSec)
	}
	if est.ProjectedUsageBytes != 980*mib {
		t.Errorf("projected = %d, want %d", est.ProjectedUsageBytes, 980*mib)
	}
	if est.TimeToThresholdSeconds == nil {
		t.Errorf("TTE must be set")
	} else if math.Abs(*est.TimeToThresholdSeconds-44) > 1e-6 {
		t.Errorf("projected TTE = %v, want 44", *est.TimeToThresholdSeconds)
	}
	if got := NextLevel(LevelNormal, Risk{UsageBytes: est.ProjectedUsageBytes, ThresholdBytes: threshold, TimeToThresholdSeconds: est.TimeToThresholdSeconds, Quality: est.Quality}, cfg); got != LevelWarning {
		t.Errorf("level on projected usage = %s, want %s", got, LevelWarning)
	}
	readingTTE := 134.0
	if got := NextLevel(LevelNormal, Risk{UsageBytes: 890 * mib, ThresholdBytes: threshold, TimeToThresholdSeconds: &readingTTE, Quality: QualityOK}, cfg); got != LevelNormal {
		t.Errorf("level on reading alone = %s, want %s", got, LevelNormal)
	}
}

// TestV5LiveRunJump10SlopeDoesNotCollapseTTE replays the v5 live run.
// The run date is 9 Dec 2026.
// Manager is v19 and run number is 3.
// It uses the exact jump size.
// Fill stays at 0.85 MiB/s.
// Limit is 1 GiB, poll is 5s, and prefill is 70 MiB.
// Policy started after the app became Ready.
// Jump 10 at 04:33:03Z moved the value from 777.2 MB to 875.5 MB.
// The jump added 98,222,080 B.
// On v5, the code suppressed the burst.
// The jump was a sensor step.
// But regression slope read the step as a ramp.
// It rose to 2,104,759 B/s at the jump poll.
// It rose to 3,507,931 B/s one poll later.
// It rose to 4,209,518 B/s two polls later.
// Thus TTE fell from 93.66s to 50.96s to 36.51s in 10s.
// Phase moved from Normal to Notice to Critical.
// It skipped Warning.
// The series below uses the same 98,222,080 B jump.
// Steps sit 110s apart.
// Step rate is 892,928 B/s.
// The jump occurs at the third change.
// The mechanism uses only the window and step rate.
// Thus three changes reproduce the failure exactly.
// With v6, the step rate governs from the jump poll.
// Velocity is 892,928 B/s.
// TTE moves down through 222.10s, 217.10s, and 212.10s as age grows.
// Level stays Normal throughout.
func TestV5LiveRunJump10SlopeDoesNotCollapseTTE(t *testing.T) {
	base := time.Date(2026, 12, 9, 4, 20, 40, 0, time.UTC)
	threshold := int64(1 << 30)
	cfg := dca1620Budget()
	const jump = int64(98222080)

	series := func(end int) []Sample {
		var samples []Sample
		for s := 0; s <= end; s += 5 {
			used := int64(580755840)
			if s >= 110 {
				used = 678977920
			}
			if s >= 220 {
				used = 777200000
			}
			if s >= 330 {
				used = 875422080
			}
			samples = append(samples, Sample{Time: base.Add(time.Duration(s) * time.Second), UsedBytes: used})
		}
		return samples
	}

	// The live jump size is 875,422,080 - 777,200,000.
	if got := int64(875422080) - int64(777200000); got != jump {
		t.Fatalf("jump size = %d, want %d", got, jump)
	}

	for _, tc := range []struct {
		end      int
		wantTTE  float64
		wantProj int64
	}{
		{330, 222.10, 875422080},
		{335, 217.10, 879886720},
		{340, 212.10, 884351360},
	} {
		now := base.Add(time.Duration(tc.end) * time.Second)
		est := Estimate(series(tc.end), threshold, now, 2*time.Minute, 90*time.Second)
		if math.Abs(est.VelocityBytesPerSec-892928) > 1e-6 {
			t.Errorf("t=%ds: velocity = %v, want the 892,928 B/s step rate (slope capped)", tc.end, est.VelocityBytesPerSec)
		}
		if est.ProjectedUsageBytes != tc.wantProj {
			t.Errorf("t=%ds: projected = %d, want %d", tc.end, est.ProjectedUsageBytes, tc.wantProj)
		}
		if est.TimeToThresholdSeconds == nil {
			t.Errorf("t=%ds: TTE must be set", tc.end)
		} else if math.Abs(*est.TimeToThresholdSeconds-tc.wantTTE) > 0.05 {
			t.Errorf("t=%ds: TTE = %v, want %v", tc.end, *est.TimeToThresholdSeconds, tc.wantTTE)
		}
		if got := NextLevel(LevelNormal, Risk{UsageBytes: est.ProjectedUsageBytes, ThresholdBytes: threshold, TimeToThresholdSeconds: est.TimeToThresholdSeconds, Quality: est.Quality}, cfg); got != LevelNormal {
			t.Errorf("t=%ds: level = %s, want %s", tc.end, got, LevelNormal)
		}
	}
	// Contrast: regression-only slope gives the live sequence on these samples.
	// It gives 2,104,759 B/s at the jump poll.
	// It gives 4,209,518 B/s two polls later.
	// v6 caps that inflation.
	regression := EstimateWith(AlgorithmRegression, series(330), threshold, base.Add(330*time.Second), 2*time.Minute, 90*time.Second)
	if math.Abs(regression.VelocityBytesPerSec-2104759) > 1 {
		t.Errorf("regression-only velocity at the jump poll = %v, want 2,104,759 B/s", regression.VelocityBytesPerSec)
	}
	regression = EstimateWith(AlgorithmRegression, series(340), threshold, base.Add(340*time.Second), 2*time.Minute, 90*time.Second)
	if math.Abs(regression.VelocityBytesPerSec-4209518) > 1 {
		t.Errorf("regression-only velocity two polls later = %v, want 4,209,518 B/s", regression.VelocityBytesPerSec)
	}
}

// TestEarlyBurstStillCritical replays a real burst at the second jump.
// Three changes do not yet exist.
// Fill is 0.5 MiB/s.
// The value steps 45 MiB each 90s.
// Prefill is 100 MiB.
// Then usage jumps 295 MiB at t=180s.
// The jump contains 45 MiB steady growth.
// It also contains a 250 MiB burst.
// Jump history predicts 90 MiB.
// Thus 295 MiB sits far above the prediction.
// The burst rate stands.
// Velocity is 59 MiB/s and TTE is ~9.9s.
// The level reaches Critical promptly.
// The step rate alone gives TTE ~199s and Normal.
// Thus the burst check causes Critical.
// The step rate does not cause Critical.
// The first jump stays below Warning.
// Its burst TTE is ~98s.
// Thus the series reaches the burst poll without a pause.
func TestEarlyBurstStillCritical(t *testing.T) {
	const mib = int64(1 << 20)
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	threshold := int64(1 << 30)
	cfg := dca1620Budget()

	var samples []Sample
	for s := 0; s <= 180; s += 5 {
		used := 100 * mib
		if s >= 90 {
			used = 145 * mib
		}
		if s >= 180 {
			used = 440 * mib
		}
		samples = append(samples, Sample{Time: base.Add(time.Duration(s) * time.Second), UsedBytes: used})
	}
	now := base.Add(180 * time.Second)
	est := Estimate(samples, threshold, now, 2*time.Minute, 90*time.Second)

	if math.Abs(est.VelocityBytesPerSec-59*float64(mib)) > 1e-6 {
		t.Errorf("velocity = %v, want the 59 MiB/s burst rate", est.VelocityBytesPerSec)
	}
	if est.TimeToThresholdSeconds == nil || math.Abs(*est.TimeToThresholdSeconds-584.0/59.0) > 0.01 {
		t.Errorf("TTE = %v, want ~9.90s", est.TimeToThresholdSeconds)
	}
	if got := NextLevel(LevelNormal, Risk{UsageBytes: est.ProjectedUsageBytes, ThresholdBytes: threshold, TimeToThresholdSeconds: est.TimeToThresholdSeconds, Quality: est.Quality}, cfg); got != LevelCritical {
		t.Errorf("level on the burst = %s, want %s", got, LevelCritical)
	}
}

// TestGenuineBurstStillCritical replays a real burst over steady fill.
// Fill is 0.5 MiB/s.
// The value steps 45 MiB each 90s.
// Then usage jumps 295 MiB at t=360s.
// The jump contains 45 MiB steady growth.
// It also contains a 250 MiB burst.
// Jump history predicts 45 MiB.
// Thus 295 MiB sits far above the prediction.
// The burst rate stands.
// Velocity is 59 MiB/s and TTE is ~8.4s.
// The level reaches Critical promptly.
// The step rate alone gives TTE ~151s and Normal.
// Thus the burst check causes Critical.
// The step rate does not cause Critical.
// Early jumps stay below Warning.
// Burst TTE values are ~98s and ~93s.
// Then a suppressed sensor step follows.
// Thus the series reaches the burst poll without a pause.
func TestGenuineBurstStillCritical(t *testing.T) {
	const mib = int64(1 << 20)
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	threshold := int64(1 << 30)
	cfg := dca1620Budget()

	var samples []Sample
	for s := 0; s <= 360; s += 5 {
		used := 100 * mib
		if s >= 90 {
			used = 145 * mib
		}
		if s >= 180 {
			used = 190 * mib
		}
		if s >= 270 {
			used = 235 * mib
		}
		if s >= 360 {
			used = 530 * mib
		}
		samples = append(samples, Sample{Time: base.Add(time.Duration(s) * time.Second), UsedBytes: used})
	}
	now := base.Add(360 * time.Second)
	est := Estimate(samples, threshold, now, 2*time.Minute, 90*time.Second)

	if math.Abs(est.VelocityBytesPerSec-59*float64(mib)) > 1e-6 {
		t.Errorf("velocity = %v, want the 59 MiB/s burst rate", est.VelocityBytesPerSec)
	}
	if est.TimeToThresholdSeconds == nil || math.Abs(*est.TimeToThresholdSeconds-494.0/59.0) > 0.01 {
		t.Errorf("TTE = %v, want ~8.37s", est.TimeToThresholdSeconds)
	}
	if got := NextLevel(LevelNormal, Risk{UsageBytes: est.ProjectedUsageBytes, ThresholdBytes: threshold, TimeToThresholdSeconds: est.TimeToThresholdSeconds, Quality: est.Quality}, cfg); got != LevelCritical {
		t.Errorf("level on the burst = %s, want %s", got, LevelCritical)
	}
}

// TestReplaySyntheticFill replays a synthetic fill sample by sample.
// The ramp runs at 10 MiB/s.
// Each step adds 100 MiB in 10s.
// Then the value freezes at 300 MiB.
// While the value stays fresh, the v3 step rate holds the ramp rate.
// It holds that rate through the flat tail.
// Velocity stays 10 MiB/s.
// TTE keeps falling.
// The v2 window slope fell toward zero after the jump left the window.
// That window had six intervals.
// Staleness ends the flat tail.
// Window emptying does not end the tail.
// The value last changes at t=30s.
// The stale limit is 30s.
// The estimate becomes stale after unchanged time passes that limit.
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
		est := Estimate(samples, threshold, now, 30*time.Second, 30*time.Second)

		// The value last changes at t=30s, at the 300MiB step.
		// The stale limit is 30s.
		// The estimate is ok while the value stays fresh.
		// It becomes stale after unchanged time passes the limit.
		// Thus the flat tail is a stale value.
		// It is not a fresh flat reading.
		// Either state must report no TTE.
		wantQuality := QualityOK
		if i >= 7 {
			wantQuality = QualityStale
		}
		if est.Quality != wantQuality {
			t.Fatalf("sample %d: quality = %q, want %q", i, est.Quality, wantQuality)
		}
		if i <= 6 {
			if est.TimeToThresholdSeconds == nil {
				t.Fatalf("sample %d: filling trace must have a TTE", i)
			}
			if *est.TimeToThresholdSeconds >= previousTTE {
				t.Errorf("sample %d: TTE %v did not fall from %v", i, *est.TimeToThresholdSeconds, previousTTE)
			}
			previousTTE = *est.TimeToThresholdSeconds
		}
		// While the value stays fresh, the step rate holds the ramp rate.
		// The ramp rate is 10 MiB/s through the flat tail.
		// At i=4, 5, 6, projected TTE is (1024-300-10*age)/10.
		// Age values are 10, 20, and 30s.
		if i >= 4 && i <= 6 {
			if math.Abs(est.VelocityBytesPerSec-float64(10<<20)) > 1e-6 {
				t.Errorf("sample %d: velocity = %v, want the held 10 MiB/s step rate", i, est.VelocityBytesPerSec)
			}
			wantTTE := (float64(threshold) - float64(300<<20) - float64(10<<20)*float64((i-3)*10)) / float64(10<<20)
			if math.Abs(*est.TimeToThresholdSeconds-wantTTE) > 1e-6 {
				t.Errorf("sample %d: TTE = %v, want %v", i, *est.TimeToThresholdSeconds, wantTTE)
			}
		}
		if i == len(usage)-1 && est.TimeToThresholdSeconds != nil {
			t.Errorf("flat tail must have no TTE, got %v", *est.TimeToThresholdSeconds)
		}
	}
}
