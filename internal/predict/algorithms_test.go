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

var algorithms = []Algorithm{
	AlgorithmConsecutive,
	AlgorithmWindowAverage,
	AlgorithmRegression,
	AlgorithmEWMA,
	AlgorithmMedianSlope,
}

func series(base time.Time, step time.Duration, usage ...int64) []Sample {
	samples := make([]Sample, len(usage))
	for i := range usage {
		samples[i] = Sample{Time: base.Add(time.Duration(i) * step), UsedBytes: usage[i]}
	}
	return samples
}

func TestAlgorithmsAgreeWithTwoSamples(t *testing.T) {
	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	samples := series(base, 10*time.Second, 1*gib, 2*gib)

	for _, alg := range algorithms {
		got := EstimateWith(alg, samples, 10*gib, base.Add(10*time.Second), time.Minute)
		if math.Abs(got.VelocityBytesPerSec-float64(gib)/10) > 1e-6 {
			t.Errorf("%s velocity = %v, want %v", alg, got.VelocityBytesPerSec, float64(gib)/10)
		}
		if got.TimeToThresholdSeconds == nil || math.Abs(*got.TimeToThresholdSeconds-80) > 1e-6 {
			t.Errorf("%s TTE = %v, want 80", alg, got.TimeToThresholdSeconds)
		}
	}
}

func TestAlgorithmsAgreeOnLinearGrowth(t *testing.T) {
	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	samples := series(base, 10*time.Second, 0, 100<<20, 200<<20, 300<<20, 400<<20, 500<<20)
	want := float64(100<<20) / 10

	for _, alg := range algorithms {
		got := EstimateWith(alg, samples, 1<<30, base.Add(50*time.Second), time.Minute)
		if math.Abs(got.VelocityBytesPerSec-want) > 1e-6 {
			t.Errorf("%s velocity = %v, want %v", alg, got.VelocityBytesPerSec, want)
		}
	}
}

func TestMedianSlopeRejectsOneOutlier(t *testing.T) {
	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	// True rate 10MiB/s; the middle sample is a one-off 50MiB jump.
	samples := series(base, 10*time.Second,
		0, 100<<20, 400<<20, 450<<20, 500<<20, 550<<20, 600<<20)

	median := EstimateWith(AlgorithmMedianSlope, samples, 0, base, 0).VelocityBytesPerSec
	if math.Abs(median-float64(100<<20)/10) > 1e-6 {
		t.Errorf("median slope = %v, want %v", median, float64(100<<20)/10)
	}
	consecutive := EstimateWith(AlgorithmConsecutive, samples, 0, base, 0).VelocityBytesPerSec
	if consecutive == median {
		t.Error("consecutive slope should be moved by the outlier")
	}
}

func TestWindowIgnoresOlderHistory(t *testing.T) {
	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	// An old fast segment must not leak into a six-interval window.
	usage := []int64{0, 500 << 20, 600 << 20, 700 << 20, 800 << 20, 900 << 20, 1000 << 20, 1100 << 20, 1200 << 20}
	samples := series(base, 10*time.Second, usage...)

	for _, alg := range []Algorithm{AlgorithmWindowAverage, AlgorithmRegression, AlgorithmEWMA, AlgorithmMedianSlope} {
		got := EstimateWith(alg, samples, 10<<30, base.Add(time.Duration(len(usage)-1)*10*time.Second), time.Minute)
		if math.Abs(got.VelocityBytesPerSec-float64(100<<20)/10) > 1e-6 {
			t.Errorf("%s velocity = %v, want the recent %v", alg, got.VelocityBytesPerSec, float64(100<<20)/10)
		}
	}
}

func TestEwmaWeightsNewestInterval(t *testing.T) {
	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	samples := series(base, 10*time.Second, 0, 0, 0, 100<<20)
	got := EstimateWith(AlgorithmEWMA, samples, 0, base, 0).VelocityBytesPerSec
	// Slopes 0, 0, 10MiB/s: 0.4*10 after one non-zero interval.
	want := ewmaAlpha * float64(100<<20) / 10
	if math.Abs(got-want) > 1e-6 {
		t.Errorf("ewma = %v, want %v", got, want)
	}
}

func TestAlgorithmsHandleFlatAndFalling(t *testing.T) {
	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	flat := series(base, 10*time.Second, 500<<20, 500<<20, 500<<20, 500<<20)
	falling := series(base, 10*time.Second, 600<<20, 500<<20, 400<<20, 300<<20)

	for _, alg := range algorithms {
		for name, samples := range map[string][]Sample{"flat": flat, "falling": falling} {
			got := EstimateWith(alg, samples, 1<<30, base.Add(30*time.Second), time.Minute)
			if got.Quality != QualityOK {
				t.Errorf("%s/%s quality = %q, want ok", alg, name, got.Quality)
			}
			if got.TimeToThresholdSeconds != nil {
				t.Errorf("%s/%s TTE = %v, want unknown", alg, name, *got.TimeToThresholdSeconds)
			}
		}
	}
}

func TestBurstSlopeKeepsLastInterval(t *testing.T) {
	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	// Flat, then an 80MiB jump in the last 10s.
	samples := series(base, 10*time.Second, 0, 0, 0, 0, 0, 0, 80<<20)

	smoothed := EstimateWith(AlgorithmRegression, samples, 0, base, 0).VelocityBytesPerSec
	burst := burstSlope(smoothed, samples)
	if math.Abs(burst-float64(80<<20)/10) > 1e-6 {
		t.Errorf("burst slope = %v, want the last interval", burst)
	}
	if burst <= smoothed {
		t.Errorf("burst %v did not exceed smoothed %v", burst, smoothed)
	}

	if got := burstSlope(100, series(base, 10*time.Second, 0, 0)); got != 100 {
		t.Errorf("falling last interval must not lower the slope, got %v", got)
	}
}

func BenchmarkEstimateAlgorithms(b *testing.B) {
	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	samples := series(base, 10*time.Second, 0, 100<<20, 210<<20, 290<<20, 410<<20, 500<<20, 610<<20)
	now := base.Add(60 * time.Second)

	for _, alg := range algorithms {
		b.Run(string(alg), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				EstimateWith(alg, samples, 1<<30, now, time.Minute)
			}
		})
	}
}
