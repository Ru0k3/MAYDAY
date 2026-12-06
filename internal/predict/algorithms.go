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
	"slices"
	"time"
)

// Algorithm is one of the five slope estimators compared in Section 6.2.
type Algorithm string

const (
	// AlgorithmConsecutive is the latest pair of samples (A).
	AlgorithmConsecutive Algorithm = "A-consecutive"
	// AlgorithmWindowAverage is the mean of interval slopes over the window (B).
	AlgorithmWindowAverage Algorithm = "B-window-average"
	// AlgorithmRegression is the least-squares slope over the window (C).
	AlgorithmRegression Algorithm = "C-linear-regression"
	// AlgorithmEWMA is an exponentially weighted mean of interval slopes (D).
	AlgorithmEWMA Algorithm = "D-ewma"
	// AlgorithmMedianSlope is the median of pairwise slopes in the window (E).
	AlgorithmMedianSlope Algorithm = "E-median-slope"
)

const (
	// windowIntervals is the history B, C, D and E smooth over: six 10s polls.
	windowIntervals = 6
	// ewmaAlpha weights the newest interval slope in D.
	ewmaAlpha = 0.4
)

// Estimate computes the shipped estimator: algorithm C (least-squares slope
// over the six-interval window) plus the burst check. C won the Section 6.2
// trace comparison; see docs/BUILD-NOTES.md, step 10. thresholdBytes <= 0
// leaves the TTE unknown. maxAge <= 0 disables the stale check.
func Estimate(samples []Sample, thresholdBytes int64, now time.Time, maxAge time.Duration) Result {
	return estimate(AlgorithmRegression, samples, thresholdBytes, now, maxAge, true)
}

// EstimateWith computes one algorithm without the burst check, so the trace
// harness can compare the five on equal terms.
func EstimateWith(alg Algorithm, samples []Sample, thresholdBytes int64, now time.Time, maxAge time.Duration) Result {
	return estimate(alg, samples, thresholdBytes, now, maxAge, false)
}

// EstimateWithBurst is EstimateWith plus the Section 6.2 last-interval check,
// so the harness can score each algorithm's burst response on equal terms.
func EstimateWithBurst(alg Algorithm, samples []Sample, thresholdBytes int64, now time.Time, maxAge time.Duration) Result {
	return estimate(alg, samples, thresholdBytes, now, maxAge, true)
}

func estimate(alg Algorithm, samples []Sample, thresholdBytes int64, now time.Time, maxAge time.Duration, burst bool) Result {
	est := Result{SampleCount: len(samples), Quality: QualityInsufficient}
	if len(samples) == 0 {
		return est
	}

	window := monotonic(samples)
	used := window
	if alg != AlgorithmConsecutive {
		used = lastWindow(window)
	}
	if len(used) > 0 {
		est.WindowSeconds = used[len(used)-1].Time.Sub(used[0].Time).Seconds()
	}

	velocity, ok := slope(alg, used)
	if !ok {
		est.ProjectedUsageBytes = samples[len(samples)-1].UsedBytes
		return est
	}
	if burst {
		velocity = burstSlope(velocity, samples)
	}
	est.VelocityBytesPerSec = velocity

	last := samples[len(samples)-1]
	// No projection without a trustworthy reading: stale data keeps the last
	// reading as the projected usage, and the level logic holds the level.
	est.ProjectedUsageBytes = last.UsedBytes

	// A future kubelet timestamp is not stale.
	if age := now.Sub(last.Time); maxAge > 0 && age > maxAge {
		est.Quality = QualityStale
		return est
	}
	est.ProjectedUsageBytes = project(velocity, last, now)
	return withTTE(est, thresholdBytes)
}

// project carries the last reading forward to now at the measured velocity,
// so a level decision uses where the Pod is now instead of where the sensor
// last saw it. The kubelet refreshes filesystem stats about every 90s, so
// without this the decision would use a reading up to 90s old. Flat,
// falling, or future readings project to the reading itself.
func project(velocity float64, last Sample, now time.Time) int64 {
	if velocity <= 0 {
		return last.UsedBytes
	}
	age := now.Sub(last.Time).Seconds()
	if age <= 0 {
		return last.UsedBytes
	}
	projected := int64(float64(last.UsedBytes) + velocity*age)
	if projected < last.UsedBytes {
		return last.UsedBytes
	}
	return projected
}

// withTTE applies the Section 6.3 threshold rules to the projected usage.
// The caller has already set velocity, quality, and ProjectedUsageBytes.
func withTTE(est Result, thresholdBytes int64) Result {
	if thresholdBytes <= 0 {
		return est
	}
	est.Quality = QualityOK
	used := est.ProjectedUsageBytes
	switch {
	case used >= thresholdBytes:
		tte := 0.0
		est.TimeToThresholdSeconds = &tte
	case est.VelocityBytesPerSec <= 0:
		// Flat or falling usage has no finite time to threshold.
	default:
		tte := float64(thresholdBytes-used) / est.VelocityBytesPerSec
		est.TimeToThresholdSeconds = &tte
	}
	return est
}

// monotonic drops samples whose timestamp does not advance, so no estimator
// divides by a zero interval or fits a duplicate point.
func monotonic(samples []Sample) []Sample {
	out := make([]Sample, 0, len(samples))
	for _, s := range samples {
		if len(out) == 0 || s.Time.After(out[len(out)-1].Time) {
			out = append(out, s)
		}
	}
	return out
}

func slope(alg Algorithm, samples []Sample) (float64, bool) {
	switch alg {
	case AlgorithmWindowAverage:
		return windowAverage(samples)
	case AlgorithmRegression:
		return regression(samples)
	case AlgorithmEWMA:
		return ewma(samples)
	case AlgorithmMedianSlope:
		return medianSlope(samples)
	default:
		return consecutive(samples)
	}
}

// lastWindow returns the newest windowIntervals+1 samples.
func lastWindow(samples []Sample) []Sample {
	if len(samples) <= windowIntervals+1 {
		return samples
	}
	return samples[len(samples)-(windowIntervals+1):]
}

func consecutive(samples []Sample) (float64, bool) {
	if len(samples) < 2 {
		return 0, false
	}
	previous, latest := samples[len(samples)-2], samples[len(samples)-1]
	delta := latest.Time.Sub(previous.Time).Seconds()
	if delta <= 0 {
		return 0, false
	}
	return float64(latest.UsedBytes-previous.UsedBytes) / delta, true
}

func windowAverage(samples []Sample) (float64, bool) {
	var sum float64
	var intervals int
	for i := 1; i < len(samples); i++ {
		delta := samples[i].Time.Sub(samples[i-1].Time).Seconds()
		if delta <= 0 {
			continue
		}
		sum += float64(samples[i].UsedBytes-samples[i-1].UsedBytes) / delta
		intervals++
	}
	if intervals == 0 {
		return 0, false
	}
	return sum / float64(intervals), true
}

func regression(samples []Sample) (float64, bool) {
	if len(samples) < 2 {
		return 0, false
	}
	base := samples[0].Time
	var sumX, sumY, sumXY, sumXX float64
	for _, s := range samples {
		x := s.Time.Sub(base).Seconds()
		y := float64(s.UsedBytes)
		sumX += x
		sumY += y
		sumXY += x * y
		sumXX += x * x
	}
	n := float64(len(samples))
	denominator := n*sumXX - sumX*sumX
	if denominator == 0 {
		return 0, false
	}
	return (n*sumXY - sumX*sumY) / denominator, true
}

func ewma(samples []Sample) (float64, bool) {
	value, started := 0.0, false
	for i := 1; i < len(samples); i++ {
		delta := samples[i].Time.Sub(samples[i-1].Time).Seconds()
		if delta <= 0 {
			continue
		}
		interval := float64(samples[i].UsedBytes-samples[i-1].UsedBytes) / delta
		if !started {
			value, started = interval, true
			continue
		}
		value = ewmaAlpha*interval + (1-ewmaAlpha)*value
	}
	return value, started
}

func medianSlope(samples []Sample) (float64, bool) {
	if len(samples) < 2 {
		return 0, false
	}
	slopes := make([]float64, 0, len(samples)*(len(samples)-1)/2)
	for i := range samples {
		for j := i + 1; j < len(samples); j++ {
			delta := samples[j].Time.Sub(samples[i].Time).Seconds()
			if delta <= 0 {
				continue
			}
			slopes = append(slopes, float64(samples[j].UsedBytes-samples[i].UsedBytes)/delta)
		}
	}
	if len(slopes) == 0 {
		return 0, false
	}
	slices.Sort(slopes)
	middle := len(slopes) / 2
	if len(slopes)%2 == 1 {
		return slopes[middle], true
	}
	return (slopes[middle-1] + slopes[middle]) / 2, true
}

// burstSlope keeps the last interval when it rises faster than the smoothed
// slope. A single 10s jump can be the whole emergency (Section 6.2).
func burstSlope(smoothed float64, samples []Sample) float64 {
	last, ok := consecutive(monotonic(samples))
	if ok && last > smoothed {
		return last
	}
	return smoothed
}
