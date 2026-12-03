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

// Package predict turns timestamped usage samples into a growth velocity and
// a time to threshold. It is pure arithmetic: no Kubernetes imports.
package predict

import "time"

// EstimateQuality tells the reader how much to trust an Estimate.
const (
	QualityOK           = "ok"
	QualityInsufficient = "insufficient"
	QualityStale        = "stale"
)

// Sample is one usage reading. Time is the measurement time from the source,
// not the time the controller fetched it.
type Sample struct {
	Time      time.Time
	UsedBytes int64
}

// Result is one prediction for one threshold.
type Result struct {
	VelocityBytesPerSec float64
	// TimeToThresholdSeconds is nil when unknown. Zero means the threshold is
	// already crossed - never a positive future time.
	TimeToThresholdSeconds *float64
	Quality                string
	SampleCount            int
	WindowSeconds          float64
}

// Estimate computes algorithm A: the slope between the two newest samples in
// chronological order. thresholdBytes <= 0 leaves the TTE unknown. maxAge <= 0
// disables the stale check.
//
// shortcut: algorithm A only - the latest pair is noisy and has no burst check.
// Algorithms B-E and their trace scoring arrive at build step 10.
func Estimate(samples []Sample, thresholdBytes int64, now time.Time, maxAge time.Duration) Result {
	est := Result{SampleCount: len(samples), Quality: QualityInsufficient}
	if len(samples) == 0 {
		return est
	}

	latest := samples[len(samples)-1]
	est.WindowSeconds = latest.Time.Sub(samples[0].Time).Seconds()

	if len(samples) < 2 {
		return est
	}
	previous := samples[len(samples)-2]
	delta := latest.Time.Sub(previous.Time).Seconds()
	if delta <= 0 {
		// Invalid interval: reject the pair rather than divide by zero.
		return est
	}
	est.VelocityBytesPerSec = float64(latest.UsedBytes-previous.UsedBytes) / delta

	// A future kubelet timestamp is not stale.
	if age := now.Sub(latest.Time); maxAge > 0 && age > maxAge {
		est.Quality = QualityStale
		return est
	}
	if thresholdBytes <= 0 {
		return est
	}

	est.Quality = QualityOK
	switch {
	case latest.UsedBytes >= thresholdBytes:
		tte := 0.0
		est.TimeToThresholdSeconds = &tte
	case est.VelocityBytesPerSec <= 0:
		// Flat or falling usage has no finite time to threshold.
	default:
		tte := float64(thresholdBytes-latest.UsedBytes) / est.VelocityBytesPerSec
		est.TimeToThresholdSeconds = &tte
	}
	return est
}
