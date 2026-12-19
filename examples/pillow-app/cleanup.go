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
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Ru0k3/MAYDAY/internal/appclient"
)

const maydayDir = ".mayday"

// JSON error key and the checkpoint states, shared so a typo cannot invent a
// new key or state.
const (
	errorKey    = "error"
	stateDone   = "done"
	stateFailed = "failed"
)

// cleanupCandidates is GET /mayday/cleanupcandidates?generation=N: the
// application names the files tied to a verified checkpoint, and only names
// files it is willing to lose.
func (a *app) cleanupCandidates(w http.ResponseWriter, r *http.Request) {
	gen, err := strconv.ParseInt(r.URL.Query().Get("generation"), 10, 64)
	if err != nil || gen <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{errorKey: "generation must be positive"})
		return
	}
	manifest, err := a.candidates(gen)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{errorKey: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, manifest)
}

func (a *app) candidates(gen int64) (manifest appclient.CleanupManifest, err error) {
	a.checkMu.Lock()
	status, ok := a.checkpoints[gen]
	entries := append([]tarEntry(nil), a.entries[gen]...)
	a.checkMu.Unlock()
	if !ok || status.State != stateDone {
		return appclient.CleanupManifest{}, fmt.Errorf("generation %d has no verified checkpoint", gen)
	}

	root, err := os.OpenRoot(a.dir)
	if err != nil {
		return appclient.CleanupManifest{}, err
	}
	defer func() {
		if cerr := root.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	manifest = appclient.CleanupManifest{Generation: gen, BaseDir: a.dir}
	for _, e := range entries {
		if strings.HasPrefix(e.name, maydayDir+"/") {
			continue // tombstones and quarantine are never candidates
		}
		info, err := root.Lstat(e.name)
		if err != nil || !info.Mode().IsRegular() {
			continue // gone, or no longer a plain file
		}
		candidate := appclient.CleanupCandidate{
			CleanupID:  fmt.Sprintf("%s/%d/%s", a.podUID, gen, e.name),
			WorkloadID: a.podUID,
			Path:       e.name,
			SizeBytes:  info.Size(),
			Generation: gen,
		}
		switch {
		case hardLinked(info):
			candidate.Classification, candidate.DependencyStatus = "hard-linked", "shared"
		case inode(info) != e.inode || info.Size() != e.size || !info.ModTime().Equal(e.modTime):
			candidate.Classification, candidate.DependencyStatus = "changed-since-checkpoint", "changed"
		default:
			candidate.Classification, candidate.DependencyStatus = "completed-output", "persisted"
			candidate.Approved = true
		}
		manifest.Candidates = append(manifest.Candidates, candidate)
	}
	return manifest, nil
}

// cleanup is POST /mayday/cleanup: tombstone, wait out the grace period,
// revalidate generation and inode, then unlink. Anything uncertain stays.
func (a *app) cleanup(w http.ResponseWriter, r *http.Request) {
	var req appclient.CleanupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{errorKey: err.Error()})
		return
	}
	result, err := a.runCleanup(req)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{errorKey: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type tombstone struct {
	Path       string `json:"path"`
	SizeBytes  int64  `json:"sizeBytes"`
	Inode      uint64 `json:"inode"`
	Action     string `json:"action"`
	LeaseID    string `json:"leaseId"`
	Generation int64  `json:"generation"`
	At         string `json:"at"`
}

type tombstoned struct {
	path    string // where the file was
	trash   string // where the tombstone put it
	size    int64
	inode   uint64
	modTime time.Time
	gen     int64 // checkpoint generation the file belongs to
}

// recordHold keeps one file-hold duration, bounded to the last 256, so the
// grace can be derived from recent measurements instead of a picked number.
func (a *app) recordHold(d time.Duration) {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	a.holdSamples = append(a.holdSamples, d)
	if len(a.holdSamples) > 256 {
		a.holdSamples = append([]time.Duration(nil), a.holdSamples[len(a.holdSamples)-256:]...)
	}
}

// p99Hold is the 99th percentile of the recorded file-hold durations. It
// reports false while fewer than 10 samples exist, so an early cleanup
// cannot derive a grace from one or two holds.
func (a *app) p99Hold() (p99 time.Duration, n int, ok bool) {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	n = len(a.holdSamples)
	if n < 10 {
		return 0, n, false
	}
	sorted := append([]time.Duration(nil), a.holdSamples...)
	slices.Sort(sorted)
	// 1-based ceil(0.99*n), as a 0-based index.
	idx := (99*n+99)/100 - 1
	idx = max(idx, 0)
	if idx >= n {
		idx = n - 1
	}
	return sorted[idx], n, true
}

// derivedGrace is the Section 10.3 grace: the p99 of the measured file-hold
// durations plus a 1s buffer for p99 estimation error, the tail beyond p99,
// and scheduling jitter. Replica lag and clock skew are zero here (one copy
// on one host, durations on the monotonic clock). With too few samples the
// configured grace is the conservative fallback. The result is capped at
// 30s so the grace plus the delete pass always fits the 90s cleanup timeout.
func (a *app) derivedGrace() (grace, p99 time.Duration, samples int) {
	p99, n, ok := a.p99Hold()
	if !ok {
		return a.grace, 0, n
	}
	grace = p99 + time.Second
	grace = min(grace, 30*time.Second)
	return grace, p99, n
}

func (a *app) runCleanup(req appclient.CleanupRequest) (result appclient.CleanupResult, err error) {
	result = appclient.CleanupResult{LeaseID: req.Lease.ID}
	if req.Lease.ID == "" {
		return result, fmt.Errorf("cleanup lease is required")
	}
	if !req.Lease.ExpiresAt.After(time.Now()) {
		return result, fmt.Errorf("cleanup lease %s expired", req.Lease.ID)
	}
	gen := req.Lease.Generation

	a.checkMu.Lock()
	status, ok := a.checkpoints[gen]
	entries := append([]tarEntry(nil), a.entries[gen]...)
	a.checkMu.Unlock()
	if !ok || status.State != stateDone {
		return result, fmt.Errorf("generation %d has no verified checkpoint", gen)
	}

	byName := make(map[string]tarEntry, len(entries))
	for _, e := range entries {
		byName[e.name] = e
	}

	a.writeMu.Lock()
	defer a.writeMu.Unlock()

	// A retried cleanup with the same lease returns the completed report. Without
	// this, the manifest is already empty and the retry would report zero
	// reclaimed bytes for data the first call really removed.
	if result, ok := a.cleanupResults[req.Lease.ID]; ok {
		return result, nil
	}

	root, err := os.OpenRoot(a.dir)
	if err != nil {
		return result, err
	}
	defer func() {
		if cerr := root.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	tombRel := filepath.Join(maydayDir, "tombstones",
		fmt.Sprintf("%d-%s.jsonl", gen, strings.ReplaceAll(req.Lease.ID, "/", "_")))
	if err := root.MkdirAll(filepath.Dir(tombRel), 0o755); err != nil {
		return result, err
	}
	tomb, err := root.OpenFile(tombRel, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return result, err
	}
	defer func() {
		if cerr := tomb.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()
	enc := json.NewEncoder(tomb)
	record := func(path string, size int64, ino uint64, action string) {
		_ = enc.Encode(tombstone{
			Path: path, SizeBytes: size, Inode: ino, Action: action,
			LeaseID: req.Lease.ID, Generation: gen, At: time.Now().UTC().Format(time.RFC3339Nano),
		})
	}

	// Only the controller's approved set is considered; approval is not
	// inferred from age or size.
	approved := map[string]appclient.CleanupCandidate{}
	for _, c := range req.Candidates {
		result.CandidateBytes += c.SizeBytes
		if c.Approved {
			approved[c.Path] = c
		}
	}

	// 1. Tombstone: rename to trash on the same filesystem, keep the bytes.
	pending := a.tombstone(root, byName, approved, gen, req.Roots, record)

	// 2. Grace: readers already holding a file finish before it is removed.
	// The grace is derived from the measured p99 file-hold duration
	// (Section 10.3), not a picked number; with too few samples the
	// configured grace is the fallback.
	grace, p99, samples := a.derivedGrace()
	log.Printf("cleanup %s: grace=%s (p99 hold=%s, samples=%d)", req.Lease.ID, grace, p99, samples)
	time.Sleep(grace)

	// 3. Revalidate the lease, generation, open handles and inode at the
	// last second, then delete. Anything uncertain is restored, not deleted.
	deleted := map[string]int64{}
	for i, t := range pending {
		if !req.Lease.ExpiresAt.After(time.Now()) {
			record(t.path, t.size, t.inode, "aborted-lease-expired")
			// An aborted cleanup must not strand files in trash: restore
			// everything still waiting, including this one.
			for _, rest := range pending[i:] {
				action := restore(root, rest)
				record(rest.path, rest.size, rest.inode, action)
			}
			break
		}
		if a.deleteOne(root, t, record) {
			result.UnlinkedBytes += t.size
			deleted[filepath.Join(a.dir, t.trash)] = t.size
		}
	}

	result.HeldOpenBytes = heldOpenBytes(deleted)
	result.ReclaimedBytes = result.UnlinkedBytes - result.HeldOpenBytes
	if a.cleanupResults == nil {
		a.cleanupResults = map[string]appclient.CleanupResult{}
	}
	a.cleanupResults[req.Lease.ID] = result
	log.Printf("cleanup %s: candidates=%d unlinked=%d held=%d reclaimed=%d",
		req.Lease.ID, result.CandidateBytes, result.UnlinkedBytes, result.HeldOpenBytes, result.ReclaimedBytes)
	return result, nil
}

// restore renames a tombstoned file back to its original path. It returns
// the audit action to record: "trash-lost" when the trash entry is gone,
// "trash-changed" when a different file now sits at the trash path (left
// alone), "restored" when the rename happened, "restore-failed" when it
// did not.
func restore(root *os.Root, t tombstoned) string {
	info, err := root.Lstat(t.trash)
	if err != nil {
		return "trash-lost"
	}
	if inode(info) != t.inode || info.Size() != t.size || !info.ModTime().Equal(t.modTime) {
		return "trash-changed"
	}
	if err := root.Rename(t.trash, t.path); err != nil {
		return "restore-failed"
	}
	return "restored"
}

// heldOpen reports whether any file descriptor in this process refers to
// path. A reader still holding a tombstoned file means the grace did not
// cover it; the file is restored, not deleted.
func heldOpen(path string) bool {
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return false
	}
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
		if err != nil || target != path {
			continue
		}
		return true
	}
	return false
}

// deleteOne revalidates one tombstoned file at the last second and deletes
// it. It returns true when the file was unlinked. Anything uncertain — a
// superseded generation, a reader still holding the file, a changed trash
// entry — is restored instead of deleted (Section 10.1).
func (a *app) deleteOne(
	root *os.Root, t tombstoned,
	record func(path string, size int64, ino uint64, action string),
) bool {
	// Generation: the checkpoint that authorised this file must still be
	// the verified one. A superseded generation kills the approval.
	a.checkMu.Lock()
	status, ok := a.checkpoints[t.gen]
	a.checkMu.Unlock()
	if !ok || status.State != stateDone {
		action := restore(root, t)
		record(t.path, t.size, t.inode, action)
		return false
	}
	// Open handles: a reader still holding the file outlived the grace.
	if heldOpen(filepath.Join(a.dir, t.trash)) {
		action := restore(root, t)
		if action == "restored" {
			action = "restored-held-open"
		}
		record(t.path, t.size, t.inode, action)
		return false
	}
	// The trash entry must still be the tombstoned file. Inode alone is not
	// proof: filesystems recycle inode numbers, so a replaced entry can
	// carry the same inode. Size and modTime must match too, the same
	// triple the tombstone step checks.
	info, err := root.Lstat(t.trash)
	if err != nil || inode(info) != t.inode || info.Size() != t.size ||
		!info.ModTime().Equal(t.modTime) || !info.Mode().IsRegular() {
		action := restore(root, t)
		record(t.path, t.size, t.inode, action)
		return false
	}
	if err := root.Remove(t.trash); err != nil {
		record(t.path, t.size, t.inode, "delete-failed")
		return false
	}
	record(t.path, t.size, t.inode, "deleted")
	return true
}

// tombstone moves each approved candidate into trash, skipping anything
// unknown, changed, hard-linked, outside the cleanup roots, or
// un-renamable. It returns the files waiting out the grace period.
func (a *app) tombstone(root *os.Root, byName map[string]tarEntry,
	approved map[string]appclient.CleanupCandidate, gen int64, roots []string,
	record func(path string, size int64, ino uint64, action string)) []tombstoned {
	var pending []tombstoned
	for name := range approved {
		rec, known := byName[name]
		if !known || !filepath.IsLocal(name) || strings.HasPrefix(name, maydayDir+"/") {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || hardLinked(info) {
			continue
		}
		if !appclient.CandidateUnderRoots(roots, a.dir, name) {
			record(name, info.Size(), inode(info), "skipped-outside-roots")
			continue
		}
		if inode(info) != rec.inode || info.Size() != rec.size || !info.ModTime().Equal(rec.modTime) {
			record(name, info.Size(), inode(info), "skipped-changed")
			continue
		}
		trash := filepath.Join(maydayDir, "trash", strconv.FormatInt(gen, 10), name)
		if err := root.MkdirAll(filepath.Dir(trash), 0o755); err != nil {
			continue
		}
		if err := root.Rename(name, trash); err != nil {
			record(name, info.Size(), inode(info), "tombstone-failed")
			continue
		}
		record(name, info.Size(), inode(info), "tombstoned")
		pending = append(pending, tombstoned{
			path: name, trash: trash, size: info.Size(),
			inode: inode(info), modTime: info.ModTime(), gen: gen,
		})
	}
	return pending
}

// heldOpenBytes counts bytes whose name is gone but a process still holds the
// file open: unlinked is not reclaimed until the last handle closes.
func heldOpenBytes(deleted map[string]int64) int64 {
	var total int64
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0
	}
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
		if err != nil {
			continue
		}
		path, ok := strings.CutSuffix(target, " (deleted)")
		if !ok {
			continue
		}
		if size, ok := deleted[path]; ok {
			total += size
		}
	}
	return total
}

func hardLinked(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink > 1
}
