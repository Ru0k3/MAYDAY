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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ru0k3/MAYDAY/internal/appclient"
)

func newCleanupApp(t *testing.T, files map[string]string) (*app, int64) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	entries, _, err := listFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{
		dir:         dir,
		podUID:      testPodUID,
		grace:       time.Millisecond,
		checkpoints: map[int64]appclient.CheckpointStatus{1: {State: stateDone, WorkloadID: testPodUID}},
		entries:     map[int64][]tarEntry{1: entries},
	}
	return a, 1
}

func TestCandidatesReportBaseDir(t *testing.T) {
	a, gen := newCleanupApp(t, map[string]string{testImageName: testFileContent})
	manifest, err := a.candidates(gen)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.BaseDir != a.dir {
		t.Fatalf("manifest BaseDir = %q, want the app dir %q", manifest.BaseDir, a.dir)
	}
	if !filepath.IsAbs(manifest.BaseDir) {
		t.Fatalf("manifest BaseDir = %q, must be absolute", manifest.BaseDir)
	}
}

func TestCandidatesApproveOnlyUnchangedCheckpointedFiles(t *testing.T) {
	a, gen := newCleanupApp(t, map[string]string{testImageName: testFileContent, testImageNameB: testFileContentB})
	if err := os.WriteFile(filepath.Join(a.dir, testImageNameB), []byte("changed!"), 0o644); err != nil {
		t.Fatal(err)
	}

	manifest, err := a.candidates(gen)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]appclient.CleanupCandidate{}
	for _, c := range manifest.Candidates {
		got[c.Path] = c
	}
	if c := got[testImageName]; !c.Approved || c.DependencyStatus != "persisted" {
		t.Fatalf("a.jpg = %+v, want approved and persisted", c)
	}
	if c := got[testImageNameB]; c.Approved || c.DependencyStatus != "changed" {
		t.Fatalf("b.jpg = %+v, want not approved and changed", c)
	}
}

func TestCandidatesRefuseUnknownGeneration(t *testing.T) {
	a, _ := newCleanupApp(t, map[string]string{testImageName: testFileContent})
	if _, err := a.candidates(2); err == nil {
		t.Fatal("generation 2 has no verified checkpoint and must be refused")
	}
}

func TestCleanupDeletesApprovedAndReportsFourNumbers(t *testing.T) {
	a, gen := newCleanupApp(t, map[string]string{testImageName: testFileContent, testImageNameB: testFileContentB})
	manifest, err := a.candidates(gen)
	if err != nil {
		t.Fatal(err)
	}

	result, err := a.runCleanup(appclient.CleanupRequest{
		Lease:      appclient.CleanupLease{ID: testLeaseID, ExpiresAt: time.Now().Add(time.Minute), Generation: gen},
		Candidates: manifest.Candidates,
	})
	if err != nil {
		t.Fatal(err)
	}

	if result.CandidateBytes != 8 || result.UnlinkedBytes != 8 || result.ReclaimedBytes != 8 || result.HeldOpenBytes != 0 {
		t.Fatalf("report = %+v", result)
	}
	for _, name := range []string{testImageName, testImageNameB} {
		if _, err := os.Stat(filepath.Join(a.dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s still exists", name)
		}
	}
	if matches, _ := filepath.Glob(filepath.Join(a.dir, ".mayday", "tombstones", "*")); len(matches) != 1 {
		t.Fatalf("tombstone files = %v, want one", matches)
	}
	if left, _ := filepath.Glob(filepath.Join(a.dir, ".mayday", "trash", "*", "*")); len(left) != 0 {
		t.Fatalf("trash not emptied: %v", left)
	}
}

// TestCleanupReplaysCompletedLease is the Section 11 replay rule: a retried
// call after a timeout must see the first call's result, not zeros for files
// that are already gone.
func TestCleanupReplaysCompletedLease(t *testing.T) {
	a, gen := newCleanupApp(t, map[string]string{testImageName: testFileContent})
	manifest, _ := a.candidates(gen)
	lease := appclient.CleanupLease{ID: testLeaseID, ExpiresAt: time.Now().Add(time.Minute), Generation: gen}

	first, err := a.runCleanup(appclient.CleanupRequest{Lease: lease, Candidates: manifest.Candidates})
	if err != nil {
		t.Fatal(err)
	}
	// The retry sees an empty manifest because the file is already deleted.
	second, err := a.runCleanup(appclient.CleanupRequest{Lease: lease})
	if err != nil {
		t.Fatal(err)
	}
	if second != first || second.ReclaimedBytes != 4 {
		t.Fatalf("replay = %+v, want the first result %+v", second, first)
	}
}

func TestCleanupRefusesExpiredLease(t *testing.T) {
	a, gen := newCleanupApp(t, map[string]string{testImageName: testFileContent})
	manifest, _ := a.candidates(gen)
	_, err := a.runCleanup(appclient.CleanupRequest{
		Lease:      appclient.CleanupLease{ID: testLeaseID, ExpiresAt: time.Now().Add(-time.Second), Generation: gen},
		Candidates: manifest.Candidates,
	})
	if err == nil {
		t.Fatal("an expired lease must abort cleanup")
	}
	if _, statErr := os.Stat(filepath.Join(a.dir, testImageName)); statErr != nil {
		t.Fatal("expired lease must not delete anything")
	}
}

func TestCleanupSkipsUnapprovedAndNonLocalPaths(t *testing.T) {
	a, gen := newCleanupApp(t, map[string]string{testImageName: testFileContent, "keep.jpg": "kkkk"})
	manifest, _ := a.candidates(gen)
	for i := range manifest.Candidates {
		if manifest.Candidates[i].Path == "keep.jpg" {
			manifest.Candidates[i].Approved = false
		}
	}
	// A hostile path must not escape the root even if it claims approval.
	manifest.Candidates = append(manifest.Candidates, appclient.CleanupCandidate{
		Path: "../outside.jpg", Approved: true, SizeBytes: 10, Generation: gen,
	})
	if err := os.WriteFile(filepath.Join(filepath.Dir(a.dir), "outside.jpg"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := a.runCleanup(appclient.CleanupRequest{
		Lease:      appclient.CleanupLease{ID: testLeaseID, ExpiresAt: time.Now().Add(time.Minute), Generation: gen},
		Candidates: manifest.Candidates,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(a.dir, "keep.jpg")); err != nil {
		t.Fatal("unapproved file was removed")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(a.dir), "outside.jpg")); err != nil {
		t.Fatal("path traversal removed a file outside the root")
	}
}

func TestCleanupEnforcesCleanupRoots(t *testing.T) {
	// Roots that contain the app dir: the candidate is deleted.
	a, gen := newCleanupApp(t, map[string]string{testImageName: testFileContent})
	manifest, _ := a.candidates(gen)
	result, err := a.runCleanup(appclient.CleanupRequest{
		Lease:      appclient.CleanupLease{ID: testLeaseID, ExpiresAt: time.Now().Add(time.Minute), Generation: gen},
		Candidates: manifest.Candidates,
		Roots:      []string{a.dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.ReclaimedBytes != 4 {
		t.Fatalf("reclaimed = %d, want 4", result.ReclaimedBytes)
	}

	// Roots that do not contain the app dir: the candidate is skipped.
	b, gen2 := newCleanupApp(t, map[string]string{testImageName: testFileContent})
	manifest2, _ := b.candidates(gen2)
	result, err = b.runCleanup(appclient.CleanupRequest{
		Lease:      appclient.CleanupLease{ID: "lease-2", ExpiresAt: time.Now().Add(time.Minute), Generation: gen2},
		Candidates: manifest2.Candidates,
		Roots:      []string{filepath.Join(b.dir, "other")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.ReclaimedBytes != 0 {
		t.Fatalf("reclaimed = %d, want 0: outside the roots", result.ReclaimedBytes)
	}
	if _, err := os.Stat(filepath.Join(b.dir, testImageName)); err != nil {
		t.Fatal("file outside the roots was removed")
	}
}

// auditActions reads the tombstone audit log for one cleanup and returns
// the actions it recorded, in order.
func auditActions(t *testing.T, dir string, gen int64, leaseID string) []string {
	t.Helper()
	rel := filepath.Join(".mayday", "tombstones", fmt.Sprintf("%d-%s.jsonl", gen, strings.ReplaceAll(leaseID, "/", "_")))
	data, err := os.ReadFile(filepath.Join(dir, rel))
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var ts tombstone
		if err := json.Unmarshal([]byte(line), &ts); err != nil {
			t.Fatal(err)
		}
		actions = append(actions, ts.Action)
	}
	return actions
}

func hasAction(actions []string, want string) bool {
	return slices.Contains(actions, want)
}

func TestP99Hold(t *testing.T) {
	a := &app{}
	if _, _, ok := a.p99Hold(); ok {
		t.Fatal("no samples must not yield a p99")
	}
	for range 9 {
		a.recordHold(10 * time.Millisecond)
	}
	if _, _, ok := a.p99Hold(); ok {
		t.Fatal("9 samples must not yield a p99")
	}
	for range 89 {
		a.recordHold(10 * time.Millisecond)
	}
	a.recordHold(100 * time.Millisecond)
	a.recordHold(100 * time.Millisecond)
	p99, n, ok := a.p99Hold()
	if !ok || n != 100 || p99 != 100*time.Millisecond {
		t.Fatalf("p99 = %s, n = %d, ok = %v, want 100ms, 100, true", p99, n, ok)
	}
	// The ring holds the last 256 samples.
	for range 300 {
		a.recordHold(time.Millisecond)
	}
	if _, n, _ := a.p99Hold(); n != 256 {
		t.Fatalf("n = %d, want the ring capped at 256", n)
	}
}

func TestDerivedGraceFromMeasuredHolds(t *testing.T) {
	a := &app{grace: 2 * time.Second}
	// Too few samples: the configured grace is the fallback.
	a.recordHold(10 * time.Millisecond)
	if grace, _, _ := a.derivedGrace(); grace != 2*time.Second {
		t.Fatalf("grace = %s, want the 2s fallback with too few samples", grace)
	}
	// Enough samples: p99 + 1s buffer.
	for range 99 {
		a.recordHold(10 * time.Millisecond)
	}
	grace, p99, n := a.derivedGrace()
	if n != 100 || p99 != 10*time.Millisecond || grace != 10*time.Millisecond+time.Second {
		t.Fatalf("grace = %s, p99 = %s, n = %d, want 1.01s, 10ms, 100", grace, p99, n)
	}
	// The cap: a huge p99 cannot push the grace past 30s.
	b := &app{grace: 2 * time.Second}
	for range 100 {
		b.recordHold(60 * time.Second)
	}
	if grace, _, _ := b.derivedGrace(); grace != 30*time.Second {
		t.Fatalf("grace = %s, want the 30s cap", grace)
	}
}

// TestCleanupRestoresHeldOpenFile is the Section 10.1 open-handle
// revalidation: a reader still holding a tombstoned file outlived the grace,
// so the file is restored, not deleted.
func TestCleanupRestoresHeldOpenFile(t *testing.T) {
	a, gen := newCleanupApp(t, map[string]string{testImageName: testFileContent})
	manifest, err := a.candidates(gen)
	if err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(filepath.Join(a.dir, testImageName))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()

	result, err := a.runCleanup(appclient.CleanupRequest{
		Lease:      appclient.CleanupLease{ID: testLeaseID, ExpiresAt: time.Now().Add(time.Minute), Generation: gen},
		Candidates: manifest.Candidates,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.ReclaimedBytes != 0 || result.UnlinkedBytes != 0 {
		t.Fatalf("report = %+v, want nothing reclaimed for a held-open file", result)
	}
	if _, err := os.Stat(filepath.Join(a.dir, testImageName)); err != nil {
		t.Fatal("a held-open file must be restored, not deleted")
	}
	if actions := auditActions(t, a.dir, gen, testLeaseID); !hasAction(actions, "restored-held-open") {
		t.Fatalf("audit = %v, want restored-held-open", actions)
	}
}

// TestCleanupRestoresOnLeaseExpiry is the Section 10.1 abort rule: when the
// lease expires mid-cleanup, everything still tombstoned is restored —
// nothing is stranded in trash.
func TestCleanupRestoresOnLeaseExpiry(t *testing.T) {
	a, gen := newCleanupApp(t, map[string]string{testImageName: testFileContent, testImageNameB: testFileContentB})
	manifest, err := a.candidates(gen)
	if err != nil {
		t.Fatal(err)
	}
	// The lease is valid when cleanup starts but expires during the grace.
	a.grace = 300 * time.Millisecond
	lease := appclient.CleanupLease{ID: testLeaseID, ExpiresAt: time.Now().Add(20 * time.Millisecond), Generation: gen}
	result, err := a.runCleanup(appclient.CleanupRequest{Lease: lease, Candidates: manifest.Candidates})
	if err != nil {
		t.Fatal(err)
	}
	if result.ReclaimedBytes != 0 || result.UnlinkedBytes != 0 {
		t.Fatalf("report = %+v, want nothing reclaimed after a lease abort", result)
	}
	for _, name := range []string{testImageName, testImageNameB} {
		if _, err := os.Stat(filepath.Join(a.dir, name)); err != nil {
			t.Fatalf("%s must be restored after a lease abort", name)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(a.dir, ".mayday", "trash", "*", "*")); len(left) != 0 {
		t.Fatalf("trash not emptied after a lease abort: %v", left)
	}
	actions := auditActions(t, a.dir, gen, testLeaseID)
	if !hasAction(actions, "aborted-lease-expired") || !hasAction(actions, "restored") {
		t.Fatalf("audit = %v, want aborted-lease-expired and restored", actions)
	}
}

// TestDeleteOneRestoresSupersededGeneration is the Section 10.1 generation
// revalidation: a checkpoint that is no longer the verified one kills the
// approval, and the file is restored.
func TestDeleteOneRestoresSupersededGeneration(t *testing.T) {
	a, gen := newCleanupApp(t, map[string]string{testImageName: testFileContent})
	byName := map[string]tarEntry{}
	for _, e := range a.entries[gen] {
		byName[e.name] = e
	}
	approved := map[string]appclient.CleanupCandidate{
		testImageName: {Path: testImageName, Approved: true, Generation: gen},
	}
	root, err := os.OpenRoot(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	var actions []string
	record := func(path string, size int64, ino uint64, action string) { actions = append(actions, action) }
	pending := a.tombstone(root, byName, approved, gen, nil, record)
	if len(pending) != 1 {
		t.Fatalf("pending = %d, want 1", len(pending))
	}
	// The generation is superseded after tombstoning: the checkpoint is no
	// longer the verified one.
	a.checkpoints[gen] = appclient.CheckpointStatus{State: stateFailed, WorkloadID: testPodUID}
	if a.deleteOne(root, pending[0], record) {
		t.Fatal("a superseded generation must not delete")
	}
	if _, err := os.Stat(filepath.Join(a.dir, testImageName)); err != nil {
		t.Fatal("the file must be restored when its generation is superseded")
	}
	if !hasAction(actions, "restored") {
		t.Fatalf("actions = %v, want restored", actions)
	}
}

// TestDeleteOneLeavesChangedTrashAlone is the audit-accuracy rule: when the
// trash entry no longer holds the tombstoned file, the audit must say so —
// it must not claim the file was restored when nothing came back.
func TestDeleteOneLeavesChangedTrashAlone(t *testing.T) {
	a, gen := newCleanupApp(t, map[string]string{testImageName: testFileContent})
	byName := map[string]tarEntry{}
	for _, e := range a.entries[gen] {
		byName[e.name] = e
	}
	approved := map[string]appclient.CleanupCandidate{
		testImageName: {Path: testImageName, Approved: true, Generation: gen},
	}
	root, err := os.OpenRoot(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	var actions []string
	record := func(path string, size int64, ino uint64, action string) { actions = append(actions, action) }
	pending := a.tombstone(root, byName, approved, gen, nil, record)
	if len(pending) != 1 {
		t.Fatalf("pending = %d, want 1", len(pending))
	}
	// Replace the trash entry with a different file: same path, new inode.
	trashAbs := filepath.Join(a.dir, pending[0].trash)
	if err := os.Remove(trashAbs); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trashAbs, []byte("intruder"), 0o644); err != nil {
		t.Fatal(err)
	}
	if a.deleteOne(root, pending[0], record) {
		t.Fatal("a changed trash entry must not be deleted")
	}
	if _, err := os.Stat(trashAbs); err != nil {
		t.Fatal("the changed trash entry must be left alone")
	}
	if _, err := os.Stat(filepath.Join(a.dir, testImageName)); !os.IsNotExist(err) {
		t.Fatal("the original must not reappear: the trash no longer holds it")
	}
	if !hasAction(actions, "trash-changed") || hasAction(actions, "restored") {
		t.Fatalf("actions = %v, want trash-changed and no restored", actions)
	}
}
