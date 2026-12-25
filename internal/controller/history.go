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

package controller

import (
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/Ru0k3/MAYDAY/internal/measure"
)

// maxSamples limits history for each Pod to 80 samples.
// At a 5s poll, 80 samples span at least two sensor steps.
// Each sensor step is ~90s.
// The step-rate estimator can then see the last two value changes.
// At a 10s poll, 80 samples span ~13 minutes.
// Code reads only the newest window and the last two changes.
// Extra history has no effect.
// A limit of 20 samples spanned ~100s at a 5s poll.
// That span covered barely one sensor step.
// The previous change usually left the history.
// The step rate was then undefined at the time of need.
const maxSamples = 80

// sampleStore keeps a rolling window for each Pod UID.
// UID keys stop a replacement Pod from inheriting predecessor history.
type sampleStore struct {
	mu      sync.Mutex
	samples map[types.UID][]measure.Sample
}

func (s *sampleStore) append(uid types.UID, sample measure.Sample) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.samples == nil {
		s.samples = make(map[types.UID][]measure.Sample)
	}
	window := append(s.samples[uid], sample)
	if len(window) > maxSamples {
		window = window[len(window)-maxSamples:]
	}
	s.samples[uid] = window
}

// window returns a copy of the sample series.
// Prediction can read the copy without the lock.
// Prediction also avoids a race with append.
func (s *sampleStore) window(uid types.UID) []measure.Sample {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]measure.Sample(nil), s.samples[uid]...)
}

func (s *sampleStore) latest(uid types.UID) (measure.Sample, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	window := s.samples[uid]
	if len(window) == 0 {
		return measure.Sample{}, false
	}
	return window[len(window)-1], true
}

// prune removes each series with a newest sample older than cutoff.
// Deleted and replaced Pods then cannot leak memory.
func (s *sampleStore) prune(cutoff time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for uid, window := range s.samples {
		if len(window) == 0 || window[len(window)-1].Fetched.Before(cutoff) {
			delete(s.samples, uid)
		}
	}
}
