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

package main

import (
	"fmt"
	"log"
	"math"
	"net/http"
	"path/filepath"
	"strconv"
	"time"
)

// rampFractions gives the Section 8.4 slow start.
// Intake reopens at one tenth of capacity.
// It then goes to half and then to full.
// It holds each step.
var rampFractions = []float64{0.1, 0.5, 1}

// rampLimit gives the maximum in-flight jobs at a ramp step.
func rampLimit(max, step int) int {
	if max < 1 {
		return 1
	}
	if step >= len(rampFractions) {
		return max
	}
	limit := int(math.Ceil(float64(max) * rampFractions[step]))
	if limit < 1 {
		limit = 1
	}
	return limit
}

// admit reserves one in-flight slot.
// It refuses a job at the current ramp limit.
// The caller must release the slot.
func (a *app) admit() bool {
	a.intakeMu.Lock()
	defer a.intakeMu.Unlock()
	limit := a.maxInflight
	if limit < 1 {
		// Tests make the app directly.
		// No configured cap means no cap.
		a.inflight++
		return true
	}
	if a.rampActive {
		limit = rampLimit(a.maxInflight, a.rampStep)
	}
	if a.inflight >= limit {
		return false
	}
	a.inflight++
	return true
}

func (a *app) release() {
	a.intakeMu.Lock()
	a.inflight--
	a.intakeMu.Unlock()
}

// startRamp reopens intake in steps after a resume.
// A pause cancels the ramp.
func (a *app) startRamp() {
	if a.rampHold <= 0 || a.maxInflight < 1 {
		return
	}
	a.intakeMu.Lock()
	a.rampGen++
	gen := a.rampGen
	a.rampActive = true
	a.rampStep = 0
	limit := rampLimit(a.maxInflight, 0)
	a.intakeMu.Unlock()

	log.Printf("resume ramp: limit=%d/%d", limit, a.maxInflight)
	time.AfterFunc(a.rampHold, func() { a.advanceRamp(gen) })
}

func (a *app) advanceRamp(gen int) {
	a.intakeMu.Lock()
	defer a.intakeMu.Unlock()
	if gen != a.rampGen || !a.rampActive {
		return
	}
	a.rampStep++
	if a.rampStep >= len(rampFractions) {
		a.rampActive = false
		log.Printf("resume ramp complete: limit=%d", a.maxInflight)
		return
	}
	limit := rampLimit(a.maxInflight, a.rampStep)
	log.Printf("resume ramp: limit=%d/%d", limit, a.maxInflight)
	time.AfterFunc(a.rampHold, func() { a.advanceRamp(gen) })
}

// stopRamp cancels a ramp in progress.
// The next resume starts at the first step.
func (a *app) stopRamp() {
	a.intakeMu.Lock()
	a.rampGen++
	a.rampActive = false
	a.intakeMu.Unlock()
}

// upload accepts one image job.
// A retry with the same Idempotency-Key gets the first result.
// It does not write the image again.
func (a *app) upload(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	if key != "" {
		a.uploadMu.Lock()
		status, ok := a.uploads[key]
		a.uploadMu.Unlock()
		if ok {
			writeJSON(w, status, map[string]any{"status": "replayed", "idempotencyKey": key})
			return
		}
	}

	if a.draining.Load() {
		retryAfter(w, http.StatusServiceUnavailable, 1)
		return
	}
	if !a.admit() {
		retryAfter(w, http.StatusTooManyRequests, 1)
		return
	}
	defer a.release()

	// A request can enter just before the pause.
	// It must not write after checkpoint takes the writer lock.
	// The app drains now. Shed the request.
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	if a.draining.Load() {
		retryAfter(w, http.StatusServiceUnavailable, 1)
		return
	}

	name := fmt.Sprintf("upload-%d.jpg", a.uploadSeq.Add(1))
	if err := a.writeImage(filepath.Join(a.dir, name), a.block); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{errorKey: err.Error()})
		return
	}
	if key != "" {
		a.uploadMu.Lock()
		a.uploads[key] = http.StatusOK
		a.uploadMu.Unlock()
	}
	// Apply processing cost outside the writer lock.
	// A checkpoint then has no delay from this cost.
	if a.jobTime > 0 {
		time.Sleep(a.jobTime)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "written", "file": name})
}

// retryAfter tells the client how long to wait.
// The flood client honours this wait.
func retryAfter(w http.ResponseWriter, code int, seconds int) {
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	writeJSON(w, code, map[string]any{"retryAfterSeconds": seconds})
}
