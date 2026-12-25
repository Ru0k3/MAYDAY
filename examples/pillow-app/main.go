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

// Command pillow-app is the Section 14.3 burst case.
// The image service writes processed images to a local directory.
// It writes until MAYDAY pauses it.
//
// It implements the Section 11 pause/resume contract.
// It also implements the Section 8.2 probe split.
// /readyz fails during drain. /healthz never fails.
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
	// grace gives the wait before hard deletion of a tombstoned file.
	grace time.Duration
	// Each write copies the reusable block payload.
	block []byte
	// fillEnabled runs the background writer.
	// Flood tests drive intake instead.
	fillEnabled bool

	// maxInflight caps concurrent jobs.
	// rampHold gives the Section 8.4 step time after resume.
	// Zero disables the ramp.
	maxInflight int
	rampHold    time.Duration
	// jobTime models processing cost.
	// A job holds its slot for at least this time.
	// The resume ramp then meters throughput and concurrency.
	jobTime    time.Duration
	intakeMu   sync.Mutex
	inflight   int
	rampStep   int
	rampActive bool
	rampGen    int

	// uploads replays a retried write.
	// Idempotency-Key is the map key.
	uploadMu  sync.Mutex
	uploads   map[string]int
	uploadSeq atomic.Int64

	// podUID is the workload identity in checkpoint reports.
	// The Downward API gives this identity.
	// A replacement Pod then cannot claim an older checkpoint.
	podUID string
	s3     s3Config

	// writeMu quiesces the writer during checkpoint creation.
	writeMu sync.Mutex

	checkMu     sync.Mutex
	checkpoints map[int64]appclient.CheckpointStatus
	// entries gives the files in each verified generation.
	// Cleanup can offer only files in the checkpoint.
	entries map[int64][]tarEntry
	// cleanupResults replays a completed cleanup after response loss.
	// The lease ID is stable for each generation.
	// A retry finds the result here.
	// It does not report zeros for files that are gone.
	cleanupResults map[string]appclient.CleanupResult

	// holds records each file hold time.
	// Checkpoint reads and image writes give these times.
	// Derive tombstone grace from measured p99 reader times.
	// See Section 10.3. Do not use a fixed guess.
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

	// The manifest reports this directory as the candidate base.
	// The path must be absolute.
	// The controller checks root membership against an absolute base.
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

// ready fails during drain.
// The EndpointSlice controller then removes the Pod.
func (a *app) ready(w http.ResponseWriter, _ *http.Request) {
	if a.draining.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ready": true})
}

// health stays up during a pause.
// A liveness failure would restart the Pod.
// The restart would discard local state that MAYDAY protects.
func (a *app) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"healthy": true})
}

// fill writes new images until drain starts.
// It then stops. It does not exit.
// It uses the same admission slots as uploads.
// The resume ramp then meters both writers.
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

// writePrefill fills the directory to a fixed size.
// It runs before the fill loop starts.
// Benchmark 2 can then measure exact checkpoint sizes.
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
