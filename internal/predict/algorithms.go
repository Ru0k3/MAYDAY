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

// Algorithm names one of five slope estimators.
// Section 6.2 compares the five estimators.
type Algorithm string

const (
	// AlgorithmConsecutive uses the latest sample pair (A).
	AlgorithmConsecutive Algorithm = "A-consecutive"
	// AlgorithmWindowAverage uses the mean interval slope in the window (B).
	AlgorithmWindowAverage Algorithm = "B-window-average"
	// AlgorithmRegression uses the least-squares slope in the window (C).
	AlgorithmRegression Algorithm = "C-linear-regression"
	// AlgorithmEWMA uses an exponentially weighted mean of interval slopes (D).
	AlgorithmEWMA Algorithm = "D-ewma"
	// AlgorithmMedianSlope uses the median of pairwise slopes in the window (E).
	AlgorithmMedianSlope Algorithm = "E-median-slope"
)

const (
	// windowIntervals sets the history for B, C, D, and E.
	// They smooth over six 10s polls.
	windowIntervals = 6
	// ewmaAlpha gives weight to the newest interval slope in D.
	ewmaAlpha = 0.4
)

// Estimate computes the shipped estimator.
// It uses algorithm C, the least-squares window slope.
// The window has six intervals.
// It adds the burst check.
// It also adds the step rate (v3).
// Jump history separates a burst from a sensor step (v4, v5).
// On a sensor step, the step rate caps the slope (v6).
// C won the Section 6.2 trace comparison.
// See docs/BUILD-NOTES.md, step 10.
// The window alone cannot carry a fill across a sensor step.
// usedBytes moves in jumps about one refresh apart.
// Between jumps, the six-interval slope falls toward zero.
// Then the projection dies.
// The v2 live run gave 9.2 MB/s at the step poll.
// It gave 1.65 MB/s one poll later.
// Warning never occurred.
// The step rate uses the last two value changes.
// It holds that rate until the next change.
// Thus the fill rate survives the ~90s value lag.
// Estimate uses the larger velocity.
// It never goes below the window slope.
// Thus it keeps the burst response and smoothing.
// Jump history gates the burst check (v4).
// A jump near the step-rate prediction is a sensor step.
// Then the step rate governs.
// A jump far above the prediction is a real burst.
// Then the burst rate stands.
// Without history, the burst stands as the safe default.
// v5 applies the same test one change earlier.
// With only two changes, the first value gives the prior rate.
// The rate uses the first change over one sensor refresh.
// See burstIsSensorStep.
// In v6, a sensor step makes the step rate govern outright.
// The window slope reads the step as a ramp.
// It stays high for a few polls.
// The step moves through the 30s window during those polls.
// Thus the slope must not exceed the step rate then.
// Otherwise, the step rate only raises velocity.
// It never lowers velocity.
// thresholdBytes <= 0 leaves the TTE unknown.
// maxAge <= 0 disables the stale check.
// projectionCap <= 0 removes the cap.
// The projection then uses the full value age.
// The controller passes the 90s sensor refresh as the cap.
// Thus an unchanged value moves forward at most one refresh.
// It does not move forward without limit.
func Estimate(samples []Sample, thresholdBytes int64, now time.Time, maxAge, projectionCap time.Duration) Result {
	return estimate(AlgorithmRegression, samples, thresholdBytes, now, maxAge, projectionCap, true, true)
}

// EstimateWith computes one algorithm without the burst check.
// Thus the trace harness compares all five on equal terms.
func EstimateWith(alg Algorithm, samples []Sample, thresholdBytes int64, now time.Time, maxAge, projectionCap time.Duration) Result {
	return estimate(alg, samples, thresholdBytes, now, maxAge, projectionCap, false, false)
}

// EstimateWithBurst adds the Section 6.2 last-interval check to EstimateWith.
// Thus the harness scores each burst response on equal terms.
func EstimateWithBurst(alg Algorithm, samples []Sample, thresholdBytes int64, now time.Time, maxAge, projectionCap time.Duration) Result {
	return estimate(alg, samples, thresholdBytes, now, maxAge, projectionCap, true, false)
}

func estimate(alg Algorithm, samples []Sample, thresholdBytes int64, now time.Time, maxAge, projectionCap time.Duration, burst, step bool) Result {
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
	// The burst check keeps the last interval after a faster rise.
	// It keeps that interval only for a real burst.
	// A sensor step also rises in one interval.
	// The value stays flat for ~90s.
	// Then it jumps by one refresh of growth.
	// Division by one poll reads steady fill as a much faster burst.
	// It can read tens of times too fast.
	// The v3 live run read 27.3 MB/s for a 2 MB/s fill.
	// TTE fell to 32.5s.
	// The level went straight to Critical and skipped Warning.
	// Jump history separates the two cases.
	// A jump near the step-rate prediction is a sensor step.
	// Then the step rate governs.
	// A jump far above the prediction is a real burst.
	// Without history, the burst stands as the safe default.
	// Only the shipped path uses this gate.
	// The trace harness keeps the unmodified burst check.
	if burst && (!step || !burstIsSensorStep(window, projectionCap)) {
		velocity = burstSlope(velocity, samples)
	}
	// The step rate gives the actual sensor-value fill rate.
	// It holds until the next change arrives.
	// The window slope fits the newest 30s at a 5s poll.
	// That window is shorter than one sensor step.
	// Thus it dilutes a jump, then forgets the jump.
	// The step rate does not decay between jumps.
	// It only raises velocity and never lowers velocity.
	// Thus a fresh burst still wins on its poll.
	// The code also keeps smoothing.
	// A sensor step is the exception (v6).
	// There, the slope reads the step as a ramp.
	// It stays high for a few polls in the window.
	// The v5 live run gave 2.10, then 3.51, then 4.21 MB/s.
	// Those values followed one step.
	// TTE fell from 93.66s to 36.51s in 10s.
	// The level skipped Warning.
	// The step rate gives the true rate.
	// Thus the step rate governs outright.
	// With fewer than two value changes, no step rate exists.
	// Then the window slope stands alone.
	if step {
		if stepRate, ok := stepVelocity(window); ok {
			if latestChangeIsSensorStep(window, projectionCap) {
				velocity = stepRate
			} else if stepRate > velocity {
				velocity = stepRate
			}
		}
	}
	est.VelocityBytesPerSec = velocity

	last := samples[len(samples)-1]
	// Do not project an untrustworthy value.
	// A stale value keeps the last reading as projected usage.
	// Level logic then holds the level.
	est.ProjectedUsageBytes = last.UsedBytes

	// Staleness uses value age, not fetch time.
	// The kubelet fs-stats timestamp advances at each fetch.
	// But usedBytes steps only about each 90s.
	// Thus value age can reach minutes.
	// Timestamp age can stay at seconds.
	// A future value-change time is not stale.
	valueAge := now.Sub(lastValueChange(samples))
	if maxAge > 0 && valueAge > maxAge {
		est.Quality = QualityStale
		return est
	}
	age := valueAge
	if projectionCap > 0 && age > projectionCap {
		age = projectionCap
	}
	est.ProjectionAgeSeconds = age.Seconds()
	est.ProjectedUsageBytes = project(velocity, last, age)
	return withTTE(est, thresholdBytes)
}

// stepVelocity gives the fill rate between the last two value changes.
// It divides growth between the newest step endpoints by their time gap.
// The sensor value steps about one refresh apart.
// Thus this rate shows actual value movement.
// It stays valid until the next change.
// A window slope decays while the value stays flat.
// This rate does not decay then.
// It needs two changes in retained history.
// With fewer changes, it reports not-ok.
// On smooth data, the value changes at each poll.
// Then this rate equals the consecutive slope.
// Samples must stay in time order.
// Their timestamps must strictly advance.
// The scan uses slice position.
func stepVelocity(samples []Sample) (float64, bool) {
	latest := -1
	for i := len(samples) - 1; i > 0; i-- {
		if samples[i].UsedBytes != samples[i-1].UsedBytes {
			if latest < 0 {
				latest = i
				continue
			}
			delta := samples[latest].Time.Sub(samples[i].Time).Seconds()
			if delta <= 0 {
				return 0, false
			}
			return float64(samples[latest].UsedBytes-samples[i].UsedBytes) / delta, true
		}
	}
	return 0, false
}

// sensorStepTolerance limits a sensor-step jump size.
// It compares the jump with the established step-rate prediction.
// The sensor refresh varies by about 2x.
// k3d observations gave 80-160s.
// Thus a jump within 2x of prediction is normal sensor variation.
// A larger jump shows recent concentrated growth.
// That growth is a real burst.
// A step classification has a bounded effect.
// The reading itself stays truthful.
// Only the look-ahead weakens for one refresh.
// The step rate absorbs the jump at the next change.
const sensorStepTolerance = 2.0

// newestChanges returns newest value-change indices, newest first.
// It returns at most n indices.
// A change sample differs from its predecessor.
// Samples must stay in time order.
// Their timestamps must strictly advance.
// The scan uses slice position.
func newestChanges(samples []Sample, n int) []int {
	var changes []int
	for i := len(samples) - 1; i > 0; i-- {
		if samples[i].UsedBytes != samples[i-1].UsedBytes {
			changes = append(changes, i)
			if len(changes) == n {
				break
			}
		}
	}
	return changes
}

// changeIsSensorStep reports a sensor step at the newest change.
// It compares the jump with the established step-rate prediction.
// The prediction covers time since the previous change.
// changes must come from newestChanges.
// It must list newest changes first.
// It must contain at least two entries.
// A jump near the prediction is a sensor step.
// A jump far above the prediction is a real burst.
// With three or more changes, two earlier changes give the prior rate (v4).
// Those changes precede the newest change.
// With only two changes, no earlier change exists.
// The prior interval starts at the first observed value.
// It ends at the previous change (v5).
// The rate divides the jump by one sensor refresh.
// It does not divide by first-sample-to-change time.
// The value moves only at refreshes.
// Thus the jump holds one refresh of growth.
// The first sample phase does not change that fact.
// First-sample-to-change time can be a few seconds.
// The growth still covers a whole refresh.
// Division by that short time gives tens of MB/s for steady fill.
// It can also let a real burst pass.
// refresh gives the sensor refresh.
// The controller passes it as the projection cap.
// Without refresh, the two-change case has no sound prior rate.
// The function then reports false.
// The burst stands as the safe default.
// With fewer than two changes, no prior interval exists.
// The function reports false.
// Samples must stay in time order.
// Their timestamps must strictly advance.
func changeIsSensorStep(samples []Sample, changes []int, refresh time.Duration) bool {
	if len(changes) < 2 {
		return false
	}
	latest, previous := changes[0], changes[1]
	var priorRate float64
	if len(changes) == 3 {
		before := changes[2]
		priorDelta := samples[previous].Time.Sub(samples[before].Time).Seconds()
		if priorDelta <= 0 {
			return false
		}
		priorRate = float64(samples[previous].UsedBytes-samples[before].UsedBytes) / priorDelta
	} else {
		// Two changes give a prior interval from the first observed value.
		// It ends at the previous change.
		// Each earlier sample holds the first value.
		// Thus the previous-change jump holds one refresh of growth.
		if refresh <= 0 {
			return false
		}
		priorRate = float64(samples[previous].UsedBytes-samples[0].UsedBytes) / refresh.Seconds()
	}
	if priorRate <= 0 {
		return false
	}
	elapsed := samples[latest].Time.Sub(samples[previous].Time).Seconds()
	if elapsed <= 0 {
		return false
	}
	actual := float64(samples[latest].UsedBytes - samples[previous].UsedBytes)
	if actual <= 0 {
		return false
	}
	return actual <= sensorStepTolerance*priorRate*elapsed
}

// burstIsSensorStep reports a sensor catch-up jump after a refresh.
// It separates that jump from a real burst.
// It adds one condition to changeIsSensorStep.
// The newest jump must occur on the latest sample.
// An older jump does not drive the burst check.
func burstIsSensorStep(samples []Sample, refresh time.Duration) bool {
	changes := newestChanges(samples, 3)
	if len(changes) < 2 {
		return false
	}
	if changes[0] != len(samples)-1 {
		return false
	}
	return changeIsSensorStep(samples, changes, refresh)
}

// latestChangeIsSensorStep reports a sensor step at the newest retained
// change.
// It reports the step at any time after that change.
// In v6, the window slope stays high after a step.
// The step moves through the 30s window.
// The least-squares slope rises near the window centre.
// Thus the verdict must cover later flat polls.
// It must not cover only the change poll.
// Unlike burstIsSensorStep, it needs no latest-sample change.
// The slope reads the step while the step stays in the window.
// With fewer than two changes, no prior interval exists.
// It then reports false.
// The current max() rule stands.
func latestChangeIsSensorStep(samples []Sample, refresh time.Duration) bool {
	return changeIsSensorStep(samples, newestChanges(samples, 3), refresh)
}

// lastValueChange returns the newest changed sample time.
// That sample differs from its predecessor.
// It marks the last sensor-value movement.
// If no sample differs, the value changed at or before the oldest sample.
// The function then returns the oldest sample time.
// That time gives a lower bound for value age.
// Samples must stay in time order.
// The scan uses slice position.
func lastValueChange(samples []Sample) time.Time {
	for i := len(samples) - 1; i > 0; i-- {
		if samples[i].UsedBytes != samples[i-1].UsedBytes {
			return samples[i].Time
		}
	}
	return samples[0].Time
}

// project carries the last reading forward by age.
// It uses the measured velocity.
// Thus a level decision uses current Pod usage.
// It does not use the last sensor movement point.
// The value steps only about each 90s.
// Without projection, a decision can use a refresh-old value.
// Flat readings project to the reading itself.
// Falling readings do the same.
// Future readings also do the same.
func project(velocity float64, last Sample, age time.Duration) int64 {
	if velocity <= 0 {
		return last.UsedBytes
	}
	if age <= 0 {
		return last.UsedBytes
	}
	projected := int64(float64(last.UsedBytes) + velocity*age.Seconds())
	if projected < last.UsedBytes {
		return last.UsedBytes
	}
	return projected
}

// withTTE applies Section 6.3 threshold rules to projected usage.
// The caller already set velocity, quality, and ProjectedUsageBytes.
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
		// Flat usage has no finite time to threshold.
		// Falling usage also has none.
	default:
		tte := float64(thresholdBytes-used) / est.VelocityBytesPerSec
		est.TimeToThresholdSeconds = &tte
	}
	return est
}

// monotonic drops samples without an advancing timestamp.
// Thus no estimator divides by a zero interval.
// No estimator fits a duplicate point.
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

// burstSlope keeps the last interval after a faster rise.
// It compares that interval with the smoothed slope.
// One 10s jump can form the whole emergency (Section 6.2).
func burstSlope(smoothed float64, samples []Sample) float64 {
	last, ok := consecutive(monotonic(samples))
	if ok && last > smoothed {
		return last
	}
	return smoothed
}
