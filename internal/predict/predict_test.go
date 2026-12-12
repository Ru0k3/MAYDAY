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

// TestEstimateValueAge covers the v2 age definition: the projection age
// counts from the last value change, not the last fetch, and caps at one
// sensor refresh. The series ramps then freezes: 0, 10, 20, 30, 30, 30, 30
// MiB at t=0..60s. The value last changes at t=30s, so the age at now is
// now-30s while the fetch age is now-60s: the two clocks disagree, which
// is what separates v2 from v1 (v1 would project 45 MiB at now=90s, v2
// projects 60 MiB). The velocity is the v3 step rate: the ramp ran at
// 1 MiB/s (10 MiB per 10s step), while the regression over the seven
// samples dilutes it to 0.5 MiB/s by averaging the ramp with the flat
// tail. The step rate recovers the true ramp rate and holds it.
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

// dca1620Threshold is the 1 GiB limit the dca1620 budget mirror is sized for.
const dca1620Threshold = 1 << 30

// dca1620Budget mirrors the controller's warningConfig (Pause 1ms, Cleanup 3s
// measured; Checkpoint 10s, Verify 5s, Buffer 10s, margin 10s estimates;
// Upload sized from the 8.9 ms/MiB measurement). For a 1 GiB threshold the
// required budget is 37.1146s and the warning band ends at 47.1146s.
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

// TestDeadReckoningEscalatesLevel checks the whole decision path: the level
// is computed from the projected usage, so a Pod whose reading still looks
// safe escalates on where it is now.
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

// TestSustainedFillProjectionBridgesWarning replays the v2 live-run
// failure shape with a sustained fill instead of a single step: the value
// steps every 90s (the sensor refresh) at a steady 2 MiB/s, 5s polls. At
// t=150s the reading is 824 MiB against a 1 GiB threshold — reading TTE
// 100s, Normal — while the projection, 60s of age at the held 2 MiB/s
// step rate, reaches 944 MiB and TTE 40s, inside the Warning band. v2's
// window slope is zero here (the newest 30s are flat), so without the
// step rate the level stays Normal; that is the exact gap v3 closes.
func TestSustainedFillProjectionBridgesWarning(t *testing.T) {
	const mib = int64(1 << 20)
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	threshold := int64(1 << 30)
	cfg := dca1620Budget()

	// 5s polls from t=-90s to t=150s. The value steps 180 MiB every 90s:
	// 464 MiB until t=0, 644 MiB until t=90, 824 MiB after.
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

	// The level on the projection is Warning; on the reading alone it is
	// Normal (reading TTE 100s, past twice the 47.11s warning budget).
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

	// v2's window slope on the same samples is zero: the newest 30s are
	// flat, so without the step rate there is no TTE and no Warning.
	regression := EstimateWith(AlgorithmRegression, samples, threshold, now, 2*time.Minute, 90*time.Second)
	if regression.VelocityBytesPerSec != 0 {
		t.Errorf("regression-only velocity = %v, want 0 (flat 30s window)", regression.VelocityBytesPerSec)
	}
	if regression.TimeToThresholdSeconds != nil {
		t.Errorf("regression-only TTE = %v, want unknown", *regression.TimeToThresholdSeconds)
	}
}

// TestBurstIsSensorStep pins the v4/v5 rule directly: the newest jump is a
// sensor step when it is near the size the established step rate predicts
// over the time since the previous change. Three changes at 1 MiB/s, 90s
// apart, predict a 90 MiB jump; 90 MiB is a step, exactly 2x (180 MiB)
// is still a step, just above 2x is a burst. With two changes the prior
// rate comes from the first observed value to the first change, over one
// sensor refresh (v5): the same 90 MiB jump is a step, and a 190 MiB jump
// is a burst. The refresh denominator matters: when the first sample
// falls 5s before a refresh, the raw time from the first sample to the
// change would read the 90 MiB jump as 18 MiB/s and let a 340 MiB burst
// through as a step; over the refresh it is 1 MiB/s and the burst stands.
// With fewer than two changes, or no refresh given, there is no prior
// rate, so the burst stands; a falling prior rate is no established fill
// rate either.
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
// shape with history: a sustained fill at 1 MiB/s, the value stepping
// 90 MiB every 90s (5s polls), 620 MiB prefill. At the t=270s step poll
// the jump is the third change, so the jump history exists: the prior
// step rate is 1 MiB/s, the predicted jump is 90 MiB, the actual jump
// is 90 MiB, so it is a sensor step and the burst check must not fire.
// Without v4 the burst rate (90 MiB / 5s = 18 MiB/s) collapses the TTE
// to ~7s and the level skips straight to Critical. v6 caps the slope
// too: the regression slope (~1.93 MiB/s, TTE ~69s, Notice) is the same
// inflation, only smaller than the burst, so the velocity is the step
// rate (1 MiB/s), TTE 134s, Normal. At t=360s, 90s after the last
// change, the held step rate projects 890 MiB to 980 MiB, TTE 44s —
// Warning on projection while the reading TTE (134s) is still Normal.
// The v3 test already covers the quiet-poll crossing; this test pins
// the jump poll, where v4 changes the answer and v6 changes it again.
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

	// At the step poll the velocity must be the step rate, not the
	// regression slope: the jump is a sensor step, so v6 caps the slope
	// at the step rate (1 MiB/s). The step rate is the true rate: TTE
	// 134s, Normal.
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
	// Contrast: v5 left the regression slope standing here (~1.93 MiB/s,
	// TTE ~69s, Notice) — that is the inflation v6 caps.
	regression := EstimateWith(AlgorithmRegression, jump, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(regression.VelocityBytesPerSec-27.0/14.0*float64(mib)) > 1e-6 {
		t.Errorf("regression-only velocity = %v, want ~1.93 MiB/s", regression.VelocityBytesPerSec)
	}
	// Contrast: the unmodified burst check (harness) reads the same jump
	// as 18 MiB/s — that is what v4 suppresses.
	burstOnly := EstimateWithBurst(AlgorithmRegression, jump, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(burstOnly.VelocityBytesPerSec-18*float64(mib)) > 1e-6 {
		t.Errorf("harness burst velocity = %v, want 18 MiB/s", burstOnly.VelocityBytesPerSec)
	}

	// 90s after the last change the held step rate projects the reading
	// to Warning while the reading alone is still Normal.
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
// shape one change earlier: a sustained fill at 1 MiB/s, the value stepping
// 90 MiB every 90s (5s polls), 620 MiB prefill. At the t=180s step poll
// there are only two changes, so v4 leaves the burst standing: the burst
// rate (90 MiB / 5s = 18 MiB/s) collapses the TTE to ~12s and the level
// skips straight to Critical. With v5 the prior rate comes from the first
// observed value to the first change over one refresh (1 MiB/s), the
// predicted jump is 180 MiB, the actual jump is 90 MiB, so it is a sensor
// step and the burst check must not fire. v6 caps the slope too: the
// velocity is the step rate (1 MiB/s), TTE 224s, Normal — not the
// regression slope (~1.93 MiB/s, TTE ~116s) v5 left standing. At t=360s,
// 90s after the last change, the held step rate projects 890 MiB to 980
// MiB, TTE 44s — Warning on projection while the reading TTE (134s) is
// still Normal. The v4 test already covers the t=270s step poll and the
// t=360s crossing; this test pins the jump poll where v5 changes the
// answer and v6 changes it again.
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

	// At the second step poll the velocity must be the step rate, not the
	// regression slope: with two changes v5 suppresses the burst, and v6
	// caps the slope at the step rate (1 MiB/s). TTE 224s, Normal.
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
	// Contrast: v5 left the regression slope standing here (~1.93 MiB/s,
	// TTE ~116s) — that is the inflation v6 caps.
	regression := EstimateWith(AlgorithmRegression, jump, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(regression.VelocityBytesPerSec-27.0/14.0*float64(mib)) > 1e-6 {
		t.Errorf("regression-only velocity = %v, want ~1.93 MiB/s", regression.VelocityBytesPerSec)
	}
	// Contrast: the unmodified burst check (harness) reads the same jump
	// as 18 MiB/s — that is what v5 suppresses.
	burstOnly := EstimateWithBurst(AlgorithmRegression, jump, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(burstOnly.VelocityBytesPerSec-18*float64(mib)) > 1e-6 {
		t.Errorf("harness burst velocity = %v, want 18 MiB/s", burstOnly.VelocityBytesPerSec)
	}

	// 90s after the last change the held step rate projects the reading
	// to Warning while the reading alone is still Normal.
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

// TestV4LiveRunSecondJumpDoesNotBurst replays the v4 live run on InstaBox
// with its exact numbers: manager v18, 1 GiB limit, 5s poll, prefill
// 100 MiB, fill 0.85 MiB/s. First sample 130,105,344 B, jump 1 at t=86s
// to 215,826,432 B, jump 2 at t=187s to 301,547,520 B (85,721,088 B per
// jump). The 5s polls see the changes at t=90s and t=190s. At jump 2
// there are only two changes, so v4 left the burst standing: velocity
// 17.1 MB/s, TTE 44.38s, Warning on the burst — 2.7s below the line,
// while the step rate gave reading TTE ~900s and projected TTE ~867s,
// both Normal. With v5 the prior rate is the first jump over one refresh
// (85,721,088 B / 90s), the predicted jump is about 192 MB, the actual
// jump is 85,721,088 B, so it is a sensor step and the burst is
// suppressed. v6 caps the slope too: the velocity is the step rate
// (85,721,088 B over 100s on the poll grid, 857,210.88 B/s), TTE
// ~900.82s, Normal — not the regression slope v5 left standing. 90s
// later the held step rate carries the projection forward.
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
	// Contrast: v5 left the regression slope standing here (~1.84 MB/s)
	// — that is the inflation v6 caps.
	regression := EstimateWith(AlgorithmRegression, jump, threshold, now, 2*time.Minute, 90*time.Second)
	if math.Abs(regression.VelocityBytesPerSec-1836880.4571428571) > 1e-6 {
		t.Errorf("regression-only velocity = %v, want ~1.84 MB/s", regression.VelocityBytesPerSec)
	}

	// 90s after the second change the held step rate (85,721,088 B over
	// 100s — the 5s polls see the changes at t=90s and t=190s) carries the
	// projection forward; the reading alone is Normal. now is 277s, off
	// the poll grid, so the value age is 87s.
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

// TestSlopeDoesNotCollapseTTEAfterStep replays the v5 live-run failure
// shape with the slope as the culprit: a sustained fill at 1 MiB/s, the
// value stepping 90 MiB every 90s (5s polls), 620 MiB prefill. The step
// at t=270s takes the value to 890 MiB. On v5 the regression slope reads
// the step as a ramp and rises as the step moves through the 30s window
// — 1.93 MiB/s at the jump poll, 3.21 MiB/s one poll later, 3.86 MiB/s
// two polls later — so the TTE collapses 69.48s to 36.69s to 24.74s in
// 10s and the level goes Notice straight to Critical, skipping Warning
// (the reading TTE is 134s, Normal, the whole time). With v6 the step
// rate (1 MiB/s) governs from the jump poll: the velocity stays
// 1 MiB/s, the TTE ticks down 134s, 129s, 124s as the age grows, level
// Normal, and at t=360s, 90s after the last change, the held step rate
// projects 890 MiB to 980 MiB, TTE 44s — Warning on projection while
// the reading TTE (134s) is still Normal. This test pins the jump poll
// and the two polls after it, where v6 changes the answer.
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

	// At the jump poll and the two polls after it, the velocity must be
	// the step rate (1 MiB/s) and the level Normal: the slope must not
	// collapse the TTE while the step moves through the window.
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
	// Contrast: on v5 the regression slope at the jump poll is ~1.93
	// MiB/s and rises to ~3.86 MiB/s two polls later — that is the
	// inflation v6 caps.
	regression := EstimateWith(AlgorithmRegression, series(270), threshold, base.Add(270*time.Second), 2*time.Minute, 90*time.Second)
	if math.Abs(regression.VelocityBytesPerSec-27.0/14.0*float64(mib)) > 1e-6 {
		t.Errorf("regression-only velocity at the jump poll = %v, want ~1.93 MiB/s", regression.VelocityBytesPerSec)
	}
	regression = EstimateWith(AlgorithmRegression, series(280), threshold, base.Add(280*time.Second), 2*time.Minute, 90*time.Second)
	if math.Abs(regression.VelocityBytesPerSec-27.0/7.0*float64(mib)) > 1e-6 {
		t.Errorf("regression-only velocity two polls later = %v, want ~3.86 MiB/s", regression.VelocityBytesPerSec)
	}

	// 90s after the last change the held step rate projects the reading
	// to Warning while the reading alone is still Normal.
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

// TestV5LiveRunJump10SlopeDoesNotCollapseTTE replays the v5 live run
// (9 Dec 2026, manager v19, run 3) with its exact jump size: sustained
// fill 0.85 MiB/s, 1 GiB limit, 5s poll, prefill 70 MiB, policy after
// the app was Ready. Jump 10 at 04:33:03Z took the value from 777.2 MB
// to 875.5 MB, a jump of 98,222,080 B. On v5 the burst was suppressed
// (the jump is a sensor step) but the regression slope read the step as
// a ramp and rose 2,104,759 B/s at the jump poll, 3,507,931 B/s one
// poll later, 4,209,518 B/s two polls later, so the TTE collapsed
// 93.66s to 50.96s to 36.51s in 10s and the phase went Normal to Notice
// to Critical, skipping Warning. The series below puts the same jump
// (98,222,080 B, steps 110s apart, step rate 892,928 B/s) at the third
// change; the mechanism depends only on the window and the step rate,
// so three changes reproduce it exactly. With v6 the step rate governs
// from the jump poll: velocity 892,928 B/s, TTE ticking down 222.10s,
// 217.10s, 212.10s as the age grows, level Normal throughout.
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

	// The jump size is the live one: 875,422,080 - 777,200,000.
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
	// Contrast: the regression-only slope on the same samples is the
	// live sequence — 2,104,759 B/s at the jump poll, 4,209,518 B/s two
	// polls later. That is the inflation v6 caps.
	regression := EstimateWith(AlgorithmRegression, series(330), threshold, base.Add(330*time.Second), 2*time.Minute, 90*time.Second)
	if math.Abs(regression.VelocityBytesPerSec-2104759) > 1 {
		t.Errorf("regression-only velocity at the jump poll = %v, want 2,104,759 B/s", regression.VelocityBytesPerSec)
	}
	regression = EstimateWith(AlgorithmRegression, series(340), threshold, base.Add(340*time.Second), 2*time.Minute, 90*time.Second)
	if math.Abs(regression.VelocityBytesPerSec-4209518) > 1 {
		t.Errorf("regression-only velocity two polls later = %v, want 4,209,518 B/s", regression.VelocityBytesPerSec)
	}
}

// TestEarlyBurstStillCritical replays a real burst at the second jump,
// before three changes exist: 0.5 MiB/s, the value stepping 45 MiB every
// 90s, 100 MiB prefill, then a jump of 295 MiB at t=180s (45 MiB of steady
// growth plus a 250 MiB burst). The jump history predicts 90 MiB, so
// 295 MiB is far above it and the burst rate stands: velocity 59 MiB/s,
// TTE ~9.9s, Critical promptly. The step rate alone would give TTE
// ~199s (Normal), so the Critical comes from the burst check, not the
// step rate. The first jump stays below Warning (burst TTE ~98s), so the
// series reaches the burst poll without pausing.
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

// TestGenuineBurstStillCritical replays a real burst on top of a steady
// fill: 0.5 MiB/s, the value stepping 45 MiB every 90s, then a jump of
// 295 MiB at t=360s (45 MiB of steady growth plus a 250 MiB burst). The
// jump history predicts 45 MiB, so 295 MiB is far above it and the burst
// rate stands: velocity 59 MiB/s, TTE ~8.4s, Critical promptly. The step
// rate alone would give TTE ~151s (Normal), so the Critical comes from
// the burst check, not the step rate. The early jumps stay below Warning
// (burst TTE ~98s, ~93s, then a suppressed sensor step), so the series
// reaches the burst poll without pausing.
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

// TestReplaySyntheticFill replays a synthetic fill sample by sample. The
// ramp runs at 10 MiB/s (100 MiB per 10s step) and then the value freezes
// at 300 MiB. While the value is fresh, the v3 step rate holds the ramp
// rate through the flat tail — the velocity stays 10 MiB/s and the TTE
// keeps falling — where v2's window slope diluted toward zero once the
// jump left the six-interval window. The flat tail ends by staleness,
// not by the window emptying: the value last changes at t=30s, and with
// a 30s stale limit the estimate is stale once the value has sat
// unchanged for longer than the limit.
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

		// The value last changes at t=30s (the 300MiB step). With a 30s
		// stale limit the estimate is ok while the value is fresh and
		// stale once the value has sat unchanged for longer than the
		// limit: the flat tail is a stale value, not a fresh flat
		// reading. Either way it must report no TTE.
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
		// While the value is fresh, the step rate holds the 10 MiB/s
		// ramp rate through the flat tail: at i=4, 5, 6 the projected
		// TTE is (1024-300-10*age)/10 with age 10, 20, 30s.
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
