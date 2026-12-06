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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Ru0k3/MAYDAY/internal/appclient"
)

const maydayDir = ".mayday"

// JSON error key and the checkpoint stateDone state, shared so a typo cannot
// invent a new key or state.
const (
	errorKey  = "error"
	stateDone = "done"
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

	manifest = appclient.CleanupManifest{Generation: gen}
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
	path  string // where the file was
	trash string // where the tombstone put it
	size  int64
	inode uint64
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
	// shortcut: a fixed short grace, because this workload keeps no long
	// readers. Replace with measured p99 reader duration + clock skew when
	// real reader timings exist (Section 10.3).
	time.Sleep(a.grace)

	// 3. Revalidate the lease, generation and inode, then delete.
	deleted := map[string]int64{}
	for _, t := range pending {
		if !req.Lease.ExpiresAt.After(time.Now()) {
			record(t.path, t.size, t.inode, "aborted-lease-expired")
			break
		}
		info, err := root.Lstat(t.trash)
		if err != nil || inode(info) != t.inode || !info.Mode().IsRegular() {
			if err == nil && inode(info) == t.inode {
				_ = root.Rename(t.trash, t.path) // un-tombstone
			}
			record(t.path, t.size, t.inode, "restored")
			continue
		}
		if err := root.Remove(t.trash); err != nil {
			record(t.path, t.size, t.inode, "delete-failed")
			continue
		}
		record(t.path, t.size, t.inode, "deleted")
		result.UnlinkedBytes += t.size
		deleted[filepath.Join(a.dir, t.trash)] = t.size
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
		if !underRoots(roots, a.dir, name) {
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
		record(name, info.Size(), inode(info), "tombstoned")
		if err := root.Rename(name, trash); err != nil {
			continue
		}
		pending = append(pending, tombstoned{path: name, trash: trash, size: info.Size(), inode: inode(info)})
	}
	return pending
}

// underRoots reports whether the app-relative candidate resolves inside one
// of the Policy's cleanup roots. Only the app can do this check: the
// controller sees app-relative paths, while the roots are absolute and only
// the app knows its own directory. An empty root list means the Policy sets
// no bound, so everything the app offers is allowed.
func underRoots(roots []string, dir, name string) bool {
	if len(roots) == 0 {
		return true
	}
	resolved := filepath.Join(dir, name)
	for _, root := range roots {
		if root == "" {
			continue
		}
		clean := filepath.Clean(root)
		if resolved == clean || strings.HasPrefix(resolved, clean+string(filepath.Separator)) {
			return true
		}
	}
	return false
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
