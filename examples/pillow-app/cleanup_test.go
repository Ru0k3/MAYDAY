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
	"os"
	"path/filepath"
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

func TestCandidatesApproveOnlyUnchangedCheckpointedFiles(t *testing.T) {
	a, gen := newCleanupApp(t, map[string]string{testImageName: testFileContent, testImageNameB: "bbbb"})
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
	a, gen := newCleanupApp(t, map[string]string{testImageName: testFileContent, testImageNameB: "bbbb"})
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
