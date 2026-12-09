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
// over the six-interval window) plus the burst check, plus the step rate
// (v3), with the burst check disambiguated by jump history (v4, v5) and
// the slope capped by the step rate on a sensor step (v6). C won
// the Section 6.2 trace comparison; see docs/BUILD-NOTES.md, step 10. The window
// alone cannot carry a fill across the sensor step: usedBytes moves in jumps
// about a refresh apart, so between jumps the six-interval slope dilutes
// toward zero and the projection dies (v2 live run: 9.2 MB/s at the step
// poll, 1.65 MB/s one poll later, Warning never reached). The step rate is
// the rate between the last two value changes, held until the next change
// arrives, so the fill rate survives the ~90s value lag. It is the max of
// the two velocities, never below the window slope, so the burst response
// and the smoothing are kept. The burst check itself is gated by the jump
// history (v4): a jump the size the established step rate predicts is a
// sensor step, not a burst, so the step rate governs; a jump far above it
// is a real burst and the burst rate stands. With no history the burst
// stands (safe default). v5 engages the same test one change earlier: with
// only two changes the prior rate comes from the first observed value to
// the first change, over one sensor refresh (see burstIsSensorStep).
// v6: when the most recent change is a sensor step, the step rate governs
// the velocity outright — the window slope reads the step as a ramp and
// stays inflated for a few polls while the step moves through the 30s
// window, so it must not exceed the step rate in that regime. Otherwise
// the step rate only raises the velocity, never lowers it.
// thresholdBytes <= 0 leaves the TTE unknown.
// maxAge <= 0 disables the stale check. projectionCap <= 0 means no cap:
// the projection uses the full value age. The controller passes the sensor
// refresh (90s) as the cap, so a value that has sat unchanged for longer
// than one refresh is carried forward at most one refresh, not
// indefinitely.
func Estimate(samples []Sample, thresholdBytes int64, now time.Time, maxAge, projectionCap time.Duration) Result {
	return estimate(AlgorithmRegression, samples, thresholdBytes, now, maxAge, projectionCap, true, true)
}

// EstimateWith computes one algorithm without the burst check, so the trace
// harness can compare the five on equal terms.
func EstimateWith(alg Algorithm, samples []Sample, thresholdBytes int64, now time.Time, maxAge, projectionCap time.Duration) Result {
	return estimate(alg, samples, thresholdBytes, now, maxAge, projectionCap, false, false)
}

// EstimateWithBurst is EstimateWith plus the Section 6.2 last-interval check,
// so the harness can score each algorithm's burst response on equal terms.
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
	// The burst check keeps the last interval when it rises faster than the
	// smoothed slope — but only when the jump is a real burst. A sensor step
	// also rises in one interval: the value sat flat for ~90s and then
	// jumped by a whole refresh of growth, so dividing the jump by one poll
	// reads a steady fill as a burst tens of times faster than it is (v3
	// live run: 27.3 MB/s for a 2 MB/s fill, TTE 32.5s, straight to
	// Critical, Warning skipped). The jump history disambiguates: a jump
	// near the size the established step rate predicts is a sensor step,
	// so the step rate governs; a jump far above it is a real burst. With
	// no history the burst stands (safe default). Shipped path only; the
	// trace harness keeps the unmodified burst check.
	if burst && (!step || !burstIsSensorStep(window, projectionCap)) {
		velocity = burstSlope(velocity, samples)
	}
	// The step rate is the fill rate the sensor value has actually been
	// moving at, and it is held until the next change arrives. The window
	// slope is a fit over the newest 30s at 5s poll, shorter than one
	// sensor step, so it reads a jump diluted and then forgets it; the
	// step rate does not decay between jumps. It only raises the
	// velocity, never lowers it, so a fresh burst still wins on its poll
	// and the smoothing is kept — except on a sensor step (v6). There the
	// slope reads the step as a ramp and stays inflated for a few polls
	// while the step moves through the window (v5 live run: 2.10, then
	// 3.51, then 4.21 MB/s after one step, TTE collapsing 93.66s to
	// 36.51s in 10s and skipping Warning), while the step rate is the
	// true rate, so the step rate governs outright. With fewer than two
	// value changes it is undefined and the window slope stands alone.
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
	// No projection without a trustworthy value: a stale value keeps the
	// last reading as the projected usage, and the level logic holds the
	// level.
	est.ProjectedUsageBytes = last.UsedBytes

	// Staleness runs on the value's age, not the fetch time. The kubelet's
	// fs-stats timestamp advances on every fetch while usedBytes only
	// steps about every 90s, so a reading can be minutes old by its value
	// and seconds old by its timestamp. A future value-change time is not
	// stale.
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

// stepVelocity is the fill rate between the last two value changes: the
// growth between the two most recent step endpoints divided by the time
// between them. The sensor value moves in steps about a refresh apart, so
// this is the rate the value has been moving at, and it stays valid until
// the next change arrives — unlike a window slope, it does not decay while
// the value sits flat. It needs two changes in retained history; with
// fewer, it reports not-ok. On smooth data, where the value changes every
// poll, it is the consecutive slope. Samples must be in time order with
// strictly advancing timestamps; the scan is by slice position.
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

// sensorStepTolerance is how much larger a jump may be than the size the
// established step rate predicts and still count as a sensor step. The
// sensor refresh itself varies about 2x (80-160s observed on k3d), so a
// jump within 2x of the predicted size is ordinary sensor variation;
// beyond that the growth was concentrated recently, which is a real
// burst. A jump treated as a step is bounded: the reading itself is
// truthful, only the look-ahead is dulled for one refresh, and the step
// rate absorbs the jump at the next change.
const sensorStepTolerance = 2.0

// newestChanges returns the indices of the newest value changes, newest
// first, up to n. A change is a sample whose value differs from its
// predecessor. Samples must be in time order with strictly advancing
// timestamps; the scan is by slice position.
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

// changeIsSensorStep reports whether the newest change in changes is a
// sensor step: its jump is near the size the established step rate
// predicts over the time since the previous change. changes must be the
// newest change indices, newest first, from newestChanges, with at least
// two entries. A jump near the predicted size is a sensor step; a jump
// far above it is a real burst. With three or more changes the prior
// rate is the rate between the two changes before the newest one (v4).
// With only two changes there is no change before the previous one, so
// the prior interval runs from the first observed value to the previous
// change (v5) — and the rate is the jump over one sensor refresh, not
// over the time from the first sample to the change. The value only moves
// at refreshes, so that jump is one refresh of growth whatever phase the
// first sample fell in; the time from the first sample to the change can
// be a few seconds while the growth is a whole refresh, and dividing by
// it would read a steady fill as tens of MB/s and let a real burst
// through. refresh is the sensor refresh (the projection cap the
// controller passes); with no refresh given there is no sound prior rate
// for the two-change case, so it reports false and the burst stands
// (safe default). With fewer than two changes there is no prior interval
// at all, so it reports false. Samples must be in time order with
// strictly advancing timestamps.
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
		// Two changes: the prior interval is the first observed value
		// to the previous change. Every sample before the first change
		// holds that value, so the jump at the previous change is one
		// refresh of growth.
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

// burstIsSensorStep reports whether the newest jump is the sensor catching
// up after a refresh rather than a real burst. It is changeIsSensorStep
// plus one condition: the newest jump must be on the latest sample, an
// older jump is not what the burst check is reading.
func burstIsSensorStep(samples []Sample, refresh time.Duration) bool {
	changes := newestChanges(samples, 3)
	if len(changes) < 2 {
		return false
	}
	// The newest jump must be on the latest sample: an older jump is not
	// what the burst check is reading.
	if changes[0] != len(samples)-1 {
		return false
	}
	return changeIsSensorStep(samples, changes, refresh)
}

// latestChangeIsSensorStep reports whether the most recent change in
// retained history is a sensor step, whenever it happened. v6: the window
// slope stays inflated for a few polls after a step — the step moves
// through the 30s window and the least-squares slope rises as it
// approaches the centre — so the verdict must cover the change even
// after the value has gone flat again, not only on the poll the change
// lands. Unlike burstIsSensorStep it does not require the change to be
// on the latest sample, because the slope reads the step for as long as
// the step is inside the window. With fewer than two changes there is
// no prior interval, so it reports false and the current max() stands.
func latestChangeIsSensorStep(samples []Sample, refresh time.Duration) bool {
	return changeIsSensorStep(samples, newestChanges(samples, 3), refresh)
}

// lastValueChange returns the time of the newest sample whose value differs
// from its predecessor: the moment the sensor value last moved. If no
// sample differs, the value last changed at or before the oldest sample,
// so it returns the oldest sample's time, a lower bound on the value's age.
// Samples must be in time order; the scan is by slice position.
func lastValueChange(samples []Sample) time.Time {
	for i := len(samples) - 1; i > 0; i-- {
		if samples[i].UsedBytes != samples[i-1].UsedBytes {
			return samples[i].Time
		}
	}
	return samples[0].Time
}

// project carries the last reading forward by age at the measured velocity,
// so a level decision uses where the Pod is now instead of where the sensor
// value last moved. The value only steps about every 90s, so without this
// the decision would use a value up to a refresh old. Flat, falling, or
// future readings project to the reading itself.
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
