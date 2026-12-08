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

// maxSamples bounds per-Pod history: 80 samples spans at least two sensor
// steps (~90s each) at the 5s poll, so the step-rate estimator can see the
// last two value changes; at the 10s poll it is ~13 minutes, but only the
// newest window and the last two changes are ever read, so the extra
// history is inert. 20 samples spanned ~100s at 5s poll, which is barely
// one step: the previous change had usually fallen out of history and the
// step rate was undefined exactly when it was needed.
const maxSamples = 80

// sampleStore keeps a rolling window per Pod UID. Keying by UID is what keeps
// a replaced Pod from inheriting its predecessor's history.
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

// window returns a copy so prediction can read the series without holding the
// lock or racing an append.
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

// prune drops series whose newest sample is older than cutoff, so deleted or
// replaced Pods cannot leak memory.
func (s *sampleStore) prune(cutoff time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for uid, window := range s.samples {
		if len(window) == 0 || window[len(window)-1].Fetched.Before(cutoff) {
			delete(s.samples, uid)
		}
	}
}
