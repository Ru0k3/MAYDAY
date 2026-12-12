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

// Command pillow-app is the Section 14.3 burst case: an image service that
// writes processed images into a local directory until MAYDAY pauses it.
//
// It implements the Section 11 pause/resume contract and the Section 8.2 probe
// split: /readyz fails while draining, /healthz never does.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Ru0k3/MAYDAY/internal/appclient"
)

type app struct {
	basePath string
	dir      string
	every    time.Duration
	size     int64
	// grace is how long a tombstoned file waits before the hard delete.
	grace time.Duration
	// block is the reusable payload every write copies.
	block []byte
	// fillEnabled runs the background writer; flood tests drive intake instead.
	fillEnabled bool

	// maxInflight caps concurrent jobs. rampHold is the Section 8.4 step
	// duration after a resume; zero disables the ramp.
	maxInflight int
	rampHold    time.Duration
	// jobTime models processing cost: the job holds its slot at least this
	// long, so the resume ramp meters throughput, not just concurrency.
	jobTime    time.Duration
	intakeMu   sync.Mutex
	inflight   int
	rampStep   int
	rampActive bool
	rampGen    int

	// uploads replays a retried write. Idempotency-Key is the map key.
	uploadMu  sync.Mutex
	uploads   map[string]int
	uploadSeq atomic.Int64

	// podUID is the workload identity the checkpoint reports; it comes from the
	// Downward API so a replacement Pod cannot claim an older checkpoint.
	podUID string
	s3     s3Config

	// writeMu quiesces the writer while a checkpoint is taken.
	writeMu sync.Mutex

	checkMu     sync.Mutex
	checkpoints map[int64]appclient.CheckpointStatus
	// entries is the file set each verified generation captured, so cleanup
	// can only offer what the checkpoint actually holds.
	entries map[int64][]tarEntry
	// cleanupResults replays a completed cleanup whose response was lost. The
	// lease ID is stable per generation, so a retry finds it here instead of
	// reporting zeros for files that are already gone.
	cleanupResults map[string]appclient.CleanupResult

	// holds records how long each file was held open (checkpoint reads and
	// image writes), so the tombstone grace is derived from measured p99
	// reader durations (Section 10.3) instead of a picked number.
	holdMu      sync.Mutex
	holdSamples []time.Duration

	draining atomic.Bool
}

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	basePath := flag.String("base-path", "/mayday", "contract base path")
	dir := flag.String("dir", "/tmp", "where processed images are written")
	every := flag.Duration("every", 2*time.Second, "delay between images")
	size := flag.Int64("size", 20<<20, "bytes written per image")
	prefill := flag.Int64("prefill", 0, "bytes to write before filling, for benchmarks")
	grace := flag.Duration("cleanup-grace", 2*time.Second, "tombstone grace before hard delete")
	fill := flag.Bool("fill", true, "run the background writer")
	maxInflight := flag.Int("max-inflight", 4, "concurrent jobs allowed at full speed")
	rampHold := flag.Duration("ramp-hold", 5*time.Second, "how long each resume ramp step holds; 0 disables the ramp")
	jobTime := flag.Duration("job-time", 0, "minimum duration of one upload job, simulating processing")
	flag.Parse()

	// The manifest reports this directory as the candidates' base, so it
	// must be absolute: the controller can only check root membership
	// against an absolute base.
	absDir, err := filepath.Abs(*dir)
	if err != nil {
		log.Fatal(err)
	}

	podUID := os.Getenv("MAYDAY_POD_UID")
	if podUID == "" {
		podUID, _ = os.Hostname()
	}
	a := &app{
		basePath:       *basePath,
		dir:            absDir,
		every:          *every,
		size:           *size,
		grace:          *grace,
		block:          make([]byte, 1<<20),
		fillEnabled:    *fill,
		maxInflight:    *maxInflight,
		rampHold:       *rampHold,
		jobTime:        *jobTime,
		uploads:        map[string]int{},
		podUID:         podUID,
		s3:             s3ConfigFromEnv(),
		checkpoints:    map[int64]appclient.CheckpointStatus{},
		entries:        map[int64][]tarEntry{},
		cleanupResults: map[string]appclient.CleanupResult{},
	}
	if err := os.MkdirAll(a.dir, 0o755); err != nil {
		log.Fatal(err)
	}
	if *prefill > 0 {
		if err := a.writePrefill(*prefill); err != nil {
			log.Fatal(err)
		}
	}
	if a.fillEnabled {
		go a.fill()
	}

	log.Printf("pillow-app listening on %s base=%s dir=%s", *addr, *basePath, *dir)
	log.Fatal(http.ListenAndServe(*addr, a.routes()))
}

// routes wires the contract and the probes.
func (a *app) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+a.basePath+"/pause", a.pause)
	mux.HandleFunc("POST "+a.basePath+"/resume", a.resume)
	mux.HandleFunc("POST "+a.basePath+"/upload", a.upload)
	mux.HandleFunc("POST "+a.basePath+"/checkpoint", a.checkpoint)
	mux.HandleFunc("GET "+a.basePath+"/cleanupcandidates", a.cleanupCandidates)
	mux.HandleFunc("POST "+a.basePath+"/cleanup", a.cleanup)
	mux.HandleFunc("GET /readyz", a.ready)
	mux.HandleFunc("GET /healthz", a.health)
	return mux
}

func (a *app) pause(w http.ResponseWriter, r *http.Request) {
	incident := decodeIncident(r)
	a.draining.Store(true)
	a.stopRamp()
	go a.warm()
	log.Printf("paused incident=%s", incident)
	writeJSON(w, http.StatusOK, map[string]any{"paused": true, "incidentId": incident})
}

func (a *app) resume(w http.ResponseWriter, r *http.Request) {
	incident := decodeIncident(r)
	a.draining.Store(false)
	a.startRamp()
	log.Printf("resumed incident=%s", incident)
	writeJSON(w, http.StatusOK, map[string]any{"paused": false, "incidentId": incident})
}

// ready fails while draining so the EndpointSlice controller removes the Pod.
func (a *app) ready(w http.ResponseWriter, _ *http.Request) {
	if a.draining.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ready": true})
}

// health stays up during a pause: a liveness failure would restart the Pod and
// throw away the local state MAYDAY is protecting.
func (a *app) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"healthy": true})
}

// fill writes new images until draining is set, then stops without exiting.
// It takes the same admission slots as uploads, so the resume ramp meters both.
func (a *app) fill() {
	for i := 0; ; i++ {
		if a.draining.Load() || !a.admit() {
			time.Sleep(a.every)
			continue
		}
		a.writeMu.Lock()
		if a.draining.Load() {
			a.writeMu.Unlock()
			a.release()
			time.Sleep(a.every)
			continue
		}
		err := a.writeImage(filepath.Join(a.dir, fmt.Sprintf("image-%d.jpg", i)), a.block)
		a.writeMu.Unlock()
		a.release()
		if err != nil {
			log.Printf("fill: %v", err)
		}
		time.Sleep(a.every)
	}
}

func (a *app) writeImage(path string, block []byte) error {
	return a.writeSized(path, block, a.size)
}

func (a *app) writeSized(path string, block []byte, size int64) (err error) {
	if len(block) == 0 {
		block = make([]byte, 1<<20)
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	holdStart := time.Now()
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = cerr
		}
		a.recordHold(time.Since(holdStart))
	}()
	for written := int64(0); written < size; {
		n := min(size-written, int64(len(block)))
		if _, err := f.Write(block[:n]); err != nil {
			return err
		}
		written += n
	}
	return nil
}

// writePrefill fills the directory to a fixed size before the fill loop starts,
// so Benchmark 2 can measure checkpoints of exact sizes.
func (a *app) writePrefill(total int64) error {
	block := make([]byte, 1<<20)
	for i := int64(0); i*a.size < total; i++ {
		n := a.size
		if remaining := total - i*a.size; remaining < n {
			n = remaining
		}
		if err := a.writeSized(filepath.Join(a.dir, fmt.Sprintf("prefill-%d.jpg", i)), block, n); err != nil {
			return err
		}
	}
	return nil
}

func decodeIncident(r *http.Request) string {
	var body struct {
		IncidentID string `json:"incidentId"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	return body.IncidentID
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
