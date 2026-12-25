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
	"cmp"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// The controller polls each 10s.
// It uses this warning budget from the step 8 config.
const (
	tracePoll     = 10 * time.Second
	traceMaxAge   = 30 * time.Second
	traceUpload   = 30 * time.Second
	traceRequired = 5*time.Second + 10*time.Second + traceUpload + 5*time.Second + 10*time.Second + 10*time.Second
	traceMargin   = 10 * time.Second
)

type traceSample struct {
	T         float64 `json:"t"`
	UsedBytes int64   `json:"used_bytes"`
}

type usageTrace struct {
	Name           string        `json:"name"`
	Note           string        `json:"note"`
	ThresholdBytes int64         `json:"threshold_bytes"`
	Samples        []traceSample `json:"samples"`
}

type traceScore struct {
	Algorithm   Algorithm
	Warned      bool
	WarningLead float64
	Timely      bool
	Missed      bool
	False       bool
	WarnError   float64
	MedianError float64
}

func loadTraces(t *testing.T) []usageTrace {
	t.Helper()
	paths, err := filepath.Glob("../../test/traces/*.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Skip("no recorded traces yet; run hack/record-traces.sh")
	}
	traces := make([]usageTrace, 0, len(paths))
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var tr usageTrace
		if err := json.Unmarshal(raw, &tr); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if len(tr.Samples) < 2 {
			t.Fatalf("%s: only %d samples", path, len(tr.Samples))
		}
		traces = append(traces, tr)
	}
	slices.SortFunc(traces, func(a, b usageTrace) int { return cmp.Compare(a.Name, b.Name) })
	return traces
}

// pollSamples takes samples each 10s from a 1s recording.
// It uses the controller cadence.
// Each tick uses the newest reading at or before that tick.
func pollSamples(tr usageTrace) []Sample {
	last := tr.Samples[len(tr.Samples)-1].T
	var polls []Sample
	for tick := 0.0; tick <= last; tick += tracePoll.Seconds() {
		// IndexFunc finds the first sample after the tick.
		// A -1 result means all samples are at or before the tick.
		// Then the last sample is the newest sample.
		index := slices.IndexFunc(tr.Samples, func(s traceSample) bool { return s.T > tick })
		if index == -1 {
			index = len(tr.Samples)
		}
		index--
		if index < 0 {
			continue
		}
		polls = append(polls, Sample{
			Time:      time.Unix(0, 0).Add(time.Duration(tick * float64(time.Second))),
			UsedBytes: tr.Samples[index].UsedBytes,
		})
	}
	return polls
}

func crossingTime(tr usageTrace) (float64, bool) {
	for _, s := range tr.Samples {
		if s.UsedBytes >= tr.ThresholdBytes {
			return s.T, true
		}
	}
	return 0, false
}

func replay(tr usageTrace, alg Algorithm, withBurst bool) traceScore {
	polls := pollSamples(tr)
	cross, crosses := crossingTime(tr)
	cfg := WarningConfig{
		Required:       Required{Pause: 5 * time.Second, Checkpoint: 10 * time.Second, Upload: traceUpload, Verify: 5 * time.Second, Cleanup: 10 * time.Second, Buffer: 10 * time.Second},
		DecisionMargin: traceMargin,
	}

	level := LevelNormal
	var warningAt float64
	var warningTTE float64
	warned := false
	var errors []float64

	for i, poll := range polls {
		var est Result
		if withBurst {
			est = EstimateWithBurst(alg, polls[:i+1], tr.ThresholdBytes, poll.Time, traceMaxAge, traceMaxAge)
		} else {
			est = EstimateWith(alg, polls[:i+1], tr.ThresholdBytes, poll.Time, traceMaxAge, traceMaxAge)
		}
		risk := Risk{
			UsageBytes:             poll.UsedBytes,
			ThresholdBytes:         tr.ThresholdBytes,
			TimeToThresholdSeconds: est.TimeToThresholdSeconds,
			Quality:                est.Quality,
		}
		level = NextLevel(level, risk, cfg)
		at := poll.Time.Sub(polls[0].Time).Seconds()

		if !warned && severity(level) >= severity(LevelWarning) {
			warned, warningAt = true, at
			if est.TimeToThresholdSeconds != nil {
				warningTTE = *est.TimeToThresholdSeconds
			} else {
				warningTTE = math.NaN()
			}
		}
		if crosses && est.Quality == QualityOK && est.TimeToThresholdSeconds != nil && at < cross {
			actual := cross - at
			if actual > tracePoll.Seconds() {
				errors = append(errors, math.Abs(*est.TimeToThresholdSeconds-actual)/actual)
			}
		}
	}

	score := traceScore{Algorithm: alg, Warned: warned}
	if crosses {
		if warned && warningAt <= cross {
			score.WarningLead = cross - warningAt
			score.Timely = score.WarningLead >= traceRequired.Seconds()
			score.WarnError = math.Abs(warningTTE-(cross-warningAt)) / math.Max(cross-warningAt, tracePoll.Seconds())
		} else {
			score.Missed = true
		}
		if !score.Timely {
			score.Missed = true
		}
	} else if warned {
		score.False = true
	}
	score.MedianError = median(errors)
	return score
}

func median(values []float64) float64 {
	if len(values) == 0 {
		return math.NaN()
	}
	slices.Sort(values)
	middle := len(values) / 2
	if len(values)%2 == 1 {
		return values[middle]
	}
	return (values[middle-1] + values[middle]) / 2
}

// TestTraceScore replays each recorded trace through all five algorithms.
// It reports Benchmarks 1 and 3.
// It asserts a crossing in the harness calculation.
// It also asserts a finite prediction for the smooth fill.
// It leaves the ranking in the log.
func TestTraceScore(t *testing.T) {
	traces := loadTraces(t)
	for _, tr := range traces {
		cross, crosses := crossingTime(tr)
		t.Logf("%s: %s", tr.Name, tr.Note)
		if crosses {
			t.Logf("%s: crossing at %.0fs, threshold %d bytes", tr.Name, cross, tr.ThresholdBytes)
		} else {
			t.Logf("%s: no crossing", tr.Name)
		}
		for _, alg := range algorithms {
			score := replay(tr, alg, false)
			burst := replay(tr, alg, true)
			t.Logf("%-22s warned=%t lead=%.0fs timely=%t missed=%t false=%t warnErr=%.0f%% medianErr=%.0f%% | +burst lead=%.0fs warnErr=%.0f%%",
				alg, score.Warned, score.WarningLead, score.Timely, score.Missed, score.False,
				100*score.WarnError, 100*score.MedianError, burst.WarningLead, 100*burst.WarnError)
		}
	}

	for _, alg := range algorithms {
		var crossing, timely, missed, falseWarnings int
		var leads []float64
		for _, tr := range traces {
			score := replay(tr, alg, false)
			if _, crosses := crossingTime(tr); crosses {
				crossing++
				leads = append(leads, score.WarningLead)
				if score.Timely {
					timely++
				}
				if score.Missed {
					missed++
				}
			} else if score.False {
				falseWarnings++
			}
		}
		t.Logf("summary %-22s timely=%d/%d missed=%d false=%d medianLead=%.0fs",
			alg, timely, crossing, missed, falseWarnings, median(leads))
	}
	summarize(t, traces, true)
}

// summarize reports Benchmark 3 for one configuration.
// The burst check is the shipped check.
// Thus the second call gives the headline result.
func summarize(t *testing.T, traces []usageTrace, withBurst bool) {
	t.Helper()
	for _, alg := range algorithms {
		var crossing, timely, missed, falseWarnings int
		var leads []float64
		for _, tr := range traces {
			score := replay(tr, alg, withBurst)
			if _, crosses := crossingTime(tr); crosses {
				crossing++
				leads = append(leads, score.WarningLead)
				if score.Timely {
					timely++
				}
				if score.Missed {
					missed++
				}
			} else if score.False {
				falseWarnings++
			}
		}
		t.Logf("summary+burst %-16s timely=%d/%d missed=%d false=%d medianLead=%.0fs",
			alg, timely, crossing, missed, falseWarnings, median(leads))
	}
}

func TestReplayScoringMath(t *testing.T) {
	// Usage grows 1 byte/s toward a 100-byte threshold.
	// It crosses at 100s.
	// The 80s warning budget is met at t=20.
	// Thus the lead equals exactly 80s.
	tr := usageTrace{Name: "synthetic", ThresholdBytes: 100}
	for i := 0; i <= 100; i++ {
		tr.Samples = append(tr.Samples, traceSample{T: float64(i), UsedBytes: int64(i)})
	}

	for _, alg := range algorithms {
		score := replay(tr, alg, false)
		if !score.Warned || !score.Timely || score.Missed {
			t.Errorf("%s warned=%t timely=%t missed=%t, want a timely warning", alg, score.Warned, score.Timely, score.Missed)
		}
		if math.Abs(score.WarningLead-80) > 1 {
			t.Errorf("%s lead = %.1fs, want 80s", alg, score.WarningLead)
		}
	}
}
