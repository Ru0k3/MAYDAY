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

// Level is a workflow state from Section 7.
type Level string

const (
	LevelNormal   Level = "Normal"
	LevelNotice   Level = "Notice"
	LevelWarning  Level = "Warning"
	LevelCritical Level = "Critical"
	LevelRecovery Level = "Recovery"
)

// Required is T_required, split once per boundary so no phase is counted twice.
type Required struct {
	Pause      time.Duration
	Checkpoint time.Duration
	Upload     time.Duration
	Verify     time.Duration
	Cleanup    time.Duration
	Buffer     time.Duration
}

// Total sums the intervention phases.
func (r Required) Total() time.Duration {
	return r.Pause + r.Checkpoint + r.Upload + r.Verify + r.Cleanup + r.Buffer
}

// uploadMillisPerMiB is the measured checkpoint throughput from Benchmark 2
// (docs/BUILD-NOTES.md): create, multipart upload, stat, full read-back and
// re-hash take about 8.9 ms per MiB, linear in size, three runs on k3d
// against SeaweedFS. The measurement covers create and read-back too, so
// using it for Upload alone — with Checkpoint and Verify kept as separate
// guesses — stays conservative.
const uploadMillisPerMiB = 8.9

// UploadDuration estimates the upload time for a checkpoint of sizeBytes
// from measured throughput. The checkpoint taken at crisis time is about
// the threshold size, so callers pass the threshold; that overestimates the
// upload for a checkpoint taken earlier, which warns earlier, not later.
func UploadDuration(sizeBytes int64) time.Duration {
	if sizeBytes <= 0 {
		return 0
	}
	return time.Duration(float64(sizeBytes) * uploadMillisPerMiB * float64(time.Millisecond) / float64(1<<20))
}

// WarningConfig is the time budget used by the Section 6 warning rule.
type WarningConfig struct {
	Required       Required
	DecisionMargin time.Duration
}

// ForSize returns a copy of the config with Upload sized from measured
// throughput for a checkpoint of sizeBytes. With no threshold (sizeBytes
// <= 0) there is no TTE, so the budget never decides anything and Upload
// stays zero.
func (c WarningConfig) ForSize(sizeBytes int64) WarningConfig {
	c.Required.Upload = UploadDuration(sizeBytes)
	return c
}

// Risk is one risk path's current reading. Pod limit today; node pressure
// plugs into the same shape once its threshold is verified.
type Risk struct {
	UsageBytes             int64
	ThresholdBytes         int64
	TimeToThresholdSeconds *float64
	// Quality is the Estimate quality behind the TTE. A nil TTE means "not
	// growing" only when the estimate is ok; stale or thin data keeps the
	// current level.
	Quality string
}

// NextLevel applies the warning rule with hysteresis: escalation is immediate,
// de-escalation must clear a multiple of the entry threshold, so a reading that
// hovers on a boundary cannot flap.
func NextLevel(current Level, risk Risk, cfg WarningConfig) Level {
	if current == "" {
		current = LevelNormal
	}

	candidate := classify(risk, cfg)
	if current == LevelRecovery {
		// Recovery ends explicitly (Section 8.4); only a warning or worse pulls
		// it back out early.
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

	// A flat or falling series has no finite TTE. That is evidence of safety
	// only when the estimate itself is trustworthy; stale or thin data keeps
	// the level it has.
	unknownIsSafe := !known && risk.Quality == QualityOK

	switch current {
	case LevelCritical:
		// Stay critical until usage has actually fallen, not just the slope.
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
		// shortcut: the Notice band is 2x the warning budget. The step-10
		// traces score Warning lead time, not the Notice band, so no trace
		// evidence supports a different multiplier; 2x stays an untuned guess.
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
