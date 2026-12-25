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

// Package predict converts timestamped usage samples into growth velocity.
// It also computes time to threshold.
// It uses pure arithmetic.
// It imports no Kubernetes packages.
package predict

import "time"

// EstimateQuality shows how much a reader can trust an Estimate.
const (
	QualityOK           = "ok"
	QualityInsufficient = "insufficient"
	QualityStale        = "stale"
)

// Sample holds one usage reading.
// Time gives the source measurement time.
// It does not give the controller fetch time.
type Sample struct {
	Time      time.Time
	UsedBytes int64
}

// Result holds one prediction for one threshold.
type Result struct {
	VelocityBytesPerSec float64
	// TimeToThresholdSeconds is nil when the time is unknown.
	// Zero means usage already crossed the threshold.
	// Zero never means a positive future time.
	TimeToThresholdSeconds *float64
	Quality                string
	SampleCount            int
	WindowSeconds          float64
	// ProjectedUsageBytes carries usage forward to the estimate time.
	// It adds velocity times value age to the last reading.
	// It applies this step only while the Pod still grows.
	// Age starts at the last value change.
	// Age does not start at the last fetch.
	// The kubelet fs-stats timestamp advances at each fetch.
	// But usedBytes steps only about every 90s.
	// Thus fetch time does not show value age.
	// Flat usage gives the last reading.
	// Falling usage gives the last reading.
	// Fresh usage gives the last reading.
	// Too-stale usage also gives the last reading.
	// Thus callers can use this field without a condition.
	ProjectedUsageBytes int64
	// ProjectionAgeSeconds gives the value age for the projection.
	// It gives the age in seconds after the projection cap.
	// It is zero when no projection exists.
	// Too few samples can cause this zero.
	// A stale value can also cause this zero.
	ProjectionAgeSeconds float64
}
