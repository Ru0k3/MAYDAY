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
