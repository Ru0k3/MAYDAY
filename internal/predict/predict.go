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
	// ProjectedUsageBytes is the usage carried forward to the estimate time:
	// the last reading plus velocity times the reading's age, when the Pod is
	// still growing. It equals the last reading when the usage is flat,
	// falling, fresh, or too stale to project, so callers can use it
	// unconditionally.
	ProjectedUsageBytes int64
}
