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

import "time"

// Level gives a workflow state from Section 7.
type Level string

const (
	LevelNormal   Level = "Normal"
	LevelNotice   Level = "Notice"
	LevelWarning  Level = "Warning"
	LevelCritical Level = "Critical"
	LevelRecovery Level = "Recovery"
)

// Required gives T_required.
// It splits T_required once at each boundary.
// Thus the code counts no phase twice.
type Required struct {
	Pause      time.Duration
	Checkpoint time.Duration
	Upload     time.Duration
	Verify     time.Duration
	Cleanup    time.Duration
	Buffer     time.Duration
}

// Total adds the intervention phases.
func (r Required) Total() time.Duration {
	return r.Pause + r.Checkpoint + r.Upload + r.Verify + r.Cleanup + r.Buffer
}

// uploadMillisPerMiB gives measured checkpoint throughput from Benchmark 2.
// See docs/BUILD-NOTES.md for the measurement.
// Create, multipart upload, stat, full read-back, and re-hash take about 8.9
// ms per MiB.
// Time grows linearly with size.
// Three runs on k3d against SeaweedFS gave this result.
// The measurement also covers create and read-back.
// Using it only for Upload stays conservative.
// Checkpoint and Verify remain separate guesses.
const uploadMillisPerMiB = 8.9

// UploadDuration estimates upload time for a sizeBytes checkpoint.
// It uses measured throughput.
// A crisis-time checkpoint has about the threshold size.
// Thus callers pass the threshold size.
// This choice overestimates upload time for an earlier checkpoint.
// It warns earlier, not later.
func UploadDuration(sizeBytes int64) time.Duration {
	if sizeBytes <= 0 {
		return 0
	}
	return time.Duration(float64(sizeBytes) * uploadMillisPerMiB * float64(time.Millisecond) / float64(1<<20))
}

// WarningConfig gives the time budget for the Section 6 warning rule.
type WarningConfig struct {
	Required       Required
	DecisionMargin time.Duration
}

// ForSize returns a config copy.
// It sizes Upload from measured throughput for a sizeBytes checkpoint.
// sizeBytes <= 0 means no threshold exists.
// Then no TTE exists.
// The budget then decides nothing.
// Upload stays zero.
func (c WarningConfig) ForSize(sizeBytes int64) WarningConfig {
	c.Required.Upload = UploadDuration(sizeBytes)
	return c
}

// Risk gives the current reading for one risk path.
// Today the path is the Pod limit.
// Node pressure will use the same shape later.
// First, the code must verify its threshold.
type Risk struct {
	UsageBytes             int64
	ThresholdBytes         int64
	TimeToThresholdSeconds *float64
	// Quality gives the Estimate quality behind the TTE.
	// A nil TTE means "not growing" only for an ok estimate.
	// Stale data keeps the current level.
	// Thin data also keeps the current level.
	Quality string
}

// NextLevel applies the warning rule with hysteresis.
// It escalates at once.
// De-escalation must clear a multiple of the entry threshold.
// Thus a boundary-hovering reading cannot flap.
func NextLevel(current Level, risk Risk, cfg WarningConfig) Level {
	if current == "" {
		current = LevelNormal
	}

	candidate := classify(risk, cfg)
	if current == LevelRecovery {
		// Recovery ends only by an explicit step (Section 8.4).
		// Only Warning or a worse level pulls it out early.
		if severity(candidate) >= severity(LevelWarning) {
			return candidate
		}
		return LevelRecovery
	}
	if severity(candidate) >= severity(current) {
		return candidate
	}

	required := cfg.Required.Total().Seconds()
	warning := required + cfg.DecisionMargin.Seconds()
	tte, known := 0.0, risk.TimeToThresholdSeconds != nil
	if known {
		tte = *risk.TimeToThresholdSeconds
	}

	// A flat series has no finite TTE.
	// A falling series also has no finite TTE.
	// This fact shows safety only for a trustworthy estimate.
	// Stale data keeps the current level.
	// Thin data also keeps the current level.
	unknownIsSafe := !known && risk.Quality == QualityOK

	switch current {
	case LevelCritical:
		// Stay at Critical until usage actually falls.
		// A slope change alone does not end Critical.
		if risk.ThresholdBytes > 0 && risk.UsageBytes >= int64(0.95*float64(risk.ThresholdBytes)) {
			return LevelCritical
		}
		if !unknownIsSafe && (!known || tte <= 1.5*required) {
			return LevelCritical
		}
	case LevelWarning:
		if !unknownIsSafe && (!known || tte <= 1.5*warning) {
			return LevelWarning
		}
	case LevelNotice:
		if !unknownIsSafe && (!known || tte <= 3*warning) {
			return LevelNotice
		}
	}
	return candidate
}

func classify(risk Risk, cfg WarningConfig) Level {
	if risk.ThresholdBytes > 0 && risk.UsageBytes >= risk.ThresholdBytes {
		return LevelCritical
	}
	if risk.TimeToThresholdSeconds == nil {
		return LevelNormal
	}

	tte := *risk.TimeToThresholdSeconds
	required := cfg.Required.Total().Seconds()
	warning := required + cfg.DecisionMargin.Seconds()
	switch {
	case tte <= required:
		return LevelCritical
	case tte <= warning:
		return LevelWarning
	case tte <= 2*warning:
		// Shortcut: the Notice band equals 2x the warning budget.
		// Step-10 traces score Warning lead time.
		// They do not score the Notice band.
		// Thus no trace evidence supports another multiplier.
		// The 2x value remains an untuned guess.
		return LevelNotice
	default:
		return LevelNormal
	}
}

func severity(level Level) int {
	switch level {
	case LevelCritical:
		return 3
	case LevelWarning:
		return 2
	case LevelNotice:
		return 1
	default:
		return 0
	}
}
