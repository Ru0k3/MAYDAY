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
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	storagev1alpha1 "github.com/Ru0k3/MAYDAY/api/v1alpha1"
	"github.com/Ru0k3/MAYDAY/internal/appclient"
	"github.com/Ru0k3/MAYDAY/internal/predict"
)

type cleanupApp struct {
	manifest    appclient.CleanupManifest
	result      appclient.CleanupResult
	manifestErr error
	cleanupErr  error
	sent        []appclient.CleanupRequest
}

func (a *cleanupApp) Pause(context.Context, appclient.Endpoint, string) error  { return nil }
func (a *cleanupApp) Resume(context.Context, appclient.Endpoint, string) error { return nil }
func (a *cleanupApp) Checkpoint(context.Context, appclient.Endpoint, appclient.CheckpointRequest) (appclient.CheckpointStatus, error) {
	return appclient.CheckpointStatus{}, nil
}
func (a *cleanupApp) CleanupCandidates(context.Context, appclient.Endpoint, int64) (appclient.CleanupManifest, error) {
	return a.manifest, a.manifestErr
}
func (a *cleanupApp) Cleanup(_ context.Context, _ appclient.Endpoint, req appclient.CleanupRequest) (appclient.CleanupResult, error) {
	a.sent = append(a.sent, req)
	if a.cleanupErr != nil {
		return appclient.CleanupResult{}, a.cleanupErr
	}
	result := a.result
	result.LeaseID = req.Lease.ID
	return result, nil
}

func cleanupFixture() (*storagev1alpha1.StorageCheckpointPolicy, corev1.Pod, *storagev1alpha1.StorageCheckpointPolicyStatus) {
	policy, pod, status := checkpointFixture()
	status.CheckpointState = stateVerified
	status.LastCheckpointGeneration = 1
	status.ObservedUsageBytes = 1000
	return policy, pod, status
}

func TestManageCleanupSendsApprovedOnly(t *testing.T) {
	policy, pod, status := cleanupFixture()
	policy.Spec.CleanupRoots = []string{"/tmp/processed", "/tmp/cache"}
	app := &cleanupApp{
		manifest: appclient.CleanupManifest{Generation: 1, Candidates: []appclient.CleanupCandidate{
			{CleanupID: "a", WorkloadID: testPodUID, Path: "keep.jpg", Generation: 1, Approved: true, SizeBytes: 100},
			{CleanupID: "b", WorkloadID: testPodUID, Path: "active.jpg", Generation: 1, Approved: false, SizeBytes: 200},
			{CleanupID: "c", WorkloadID: testPodUID, Path: "../escape.jpg", Generation: 1, Approved: true, SizeBytes: 300},
			{CleanupID: "d", WorkloadID: testOtherPodUID, Path: "other.jpg", Generation: 1, Approved: true, SizeBytes: 400},
		}},
		result: appclient.CleanupResult{CandidateBytes: 100, UnlinkedBytes: 100, ReclaimedBytes: 100},
	}
	r := &StorageCheckpointPolicyReconciler{App: app}
	changed := false
	r.manageCleanup(context.Background(), policy, status, pod, 1, &changed)

	if len(app.sent) != 1 {
		t.Fatalf("cleanup calls = %d, want 1", len(app.sent))
	}
	sent := app.sent[0]
	if len(sent.Candidates) != 1 || sent.Candidates[0].Path != "keep.jpg" {
		t.Fatalf("sent candidates = %+v, want only keep.jpg", sent.Candidates)
	}
	if len(sent.Roots) != 2 || sent.Roots[0] != "/tmp/processed" || sent.Roots[1] != "/tmp/cache" {
		t.Fatalf("sent roots = %v, want the Policy cleanupRoots", sent.Roots)
	}
	if sent.Lease.Generation != 1 || sent.Lease.ID == "" || sent.Lease.ExpiresAt.IsZero() {
		t.Fatalf("lease must carry an id, an expiry and generation 1: %+v", sent.Lease)
	}
	if status.LastCleanupGeneration != 1 || status.CleanupState != stateDone {
		t.Fatalf("cleanup not recorded: gen=%d state=%q", status.LastCleanupGeneration, status.CleanupState)
	}
	report := status.LastCleanupReport
	if report == nil || report.CandidateBytes != 100 || report.ReclaimedBytes != 100 {
		t.Fatalf("report = %+v", report)
	}
	if !changed {
		t.Fatal("changed must be true after cleanup")
	}
}

// TestManageCleanupRejectsCandidatesOutsideRoots checks the controller root gate.
// The manifest reports its base directory.
// The controller must not send a candidate outside the Policy roots for deletion.
// This rule applies even if the app approved the candidate.
func TestManageCleanupRejectsCandidatesOutsideRoots(t *testing.T) {
	policy, pod, status := cleanupFixture()
	policy.Spec.CleanupRoots = []string{"/data/output"}
	app := &cleanupApp{
		manifest: appclient.CleanupManifest{
			Generation: 1,
			BaseDir:    "/data",
			Candidates: []appclient.CleanupCandidate{
				{CleanupID: "a", WorkloadID: testPodUID, Path: "output/keep.jpg", Generation: 1, Approved: true, SizeBytes: 100},
				{CleanupID: "b", WorkloadID: testPodUID, Path: "cache/drop.jpg", Generation: 1, Approved: true, SizeBytes: 200},
			},
		},
		result: appclient.CleanupResult{CandidateBytes: 100, UnlinkedBytes: 100, ReclaimedBytes: 100},
	}
	r := &StorageCheckpointPolicyReconciler{App: app}
	changed := false
	r.manageCleanup(context.Background(), policy, status, pod, 1, &changed)

	if len(app.sent) != 1 {
		t.Fatalf("cleanup calls = %d, want 1", len(app.sent))
	}
	sent := app.sent[0]
	if len(sent.Candidates) != 1 || sent.Candidates[0].Path != "output/keep.jpg" {
		t.Fatalf("sent candidates = %+v, want only output/keep.jpg", sent.Candidates)
	}
	if status.CleanupState != stateDone {
		t.Fatalf("cleanup state = %q, want done", status.CleanupState)
	}
}

// TestManageCleanupWithoutUsableBaseDirKeepsOldBehaviour checks unusable base directories.
// A manifest can report no base directory.
// It can also report a relative base directory.
// The controller cannot resolve a relative directory against absolute roots.
// The controller cannot check candidates in either case.
// It sends approved candidates as before.
// The app enforces the roots.
func TestManageCleanupWithoutUsableBaseDirKeepsOldBehaviour(t *testing.T) {
	for _, baseDir := range []string{"", "data"} {
		policy, pod, status := cleanupFixture()
		policy.Spec.CleanupRoots = []string{"/data/output"}
		app := &cleanupApp{
			manifest: appclient.CleanupManifest{
				Generation: 1,
				BaseDir:    baseDir,
				Candidates: []appclient.CleanupCandidate{
					{CleanupID: "a", WorkloadID: testPodUID, Path: "cache/drop.jpg", Generation: 1, Approved: true, SizeBytes: 200},
				},
			},
			result: appclient.CleanupResult{CandidateBytes: 200, UnlinkedBytes: 200, ReclaimedBytes: 200},
		}
		r := &StorageCheckpointPolicyReconciler{App: app}
		changed := false
		r.manageCleanup(context.Background(), policy, status, pod, 1, &changed)

		if len(app.sent) != 1 || len(app.sent[0].Candidates) != 1 {
			t.Fatalf("baseDir %q: sent = %+v, want the candidate sent as before", baseDir, app.sent)
		}
	}
}

// TestManageCheckpointRetriesFailedCleanup keeps failed cleanup reachable on later reconciles.
// The generation is already verified.
// This lets the attempt cap work.
// It also lets a retry work.
func TestManageCheckpointRetriesFailedCleanup(t *testing.T) {
	policy, pod, status := cleanupFixture()
	status.CleanupState = stateFailed
	status.CleanupAttempts = 1
	app := &cleanupApp{
		manifest: appclient.CleanupManifest{Generation: 1},
		result:   appclient.CleanupResult{CandidateBytes: 10, UnlinkedBytes: 10, ReclaimedBytes: 10},
	}
	r := &StorageCheckpointPolicyReconciler{App: app}
	changed := false
	r.manageCheckpoint(context.Background(), policy, status, pod, predict.LevelWarning, &changed)

	if len(app.sent) != 1 {
		t.Fatalf("cleanup calls = %d, want a retry", len(app.sent))
	}
	if status.CleanupState != stateDone || status.LastCleanupGeneration != 1 {
		t.Fatalf("retry not recorded: state=%q generation=%d", status.CleanupState, status.LastCleanupGeneration)
	}
	if status.CleanupUsageBeforeBytes != status.ObservedUsageBytes {
		t.Fatalf("retry before = %d, want the current %d", status.CleanupUsageBeforeBytes, status.ObservedUsageBytes)
	}
}

func TestManageCleanupRejectsStaleLease(t *testing.T) {
	policy, pod, status := cleanupFixture()
	app := &staleLeaseApp{cleanupApp{manifest: appclient.CleanupManifest{Generation: 1}}}
	r := &StorageCheckpointPolicyReconciler{App: app}
	changed := false
	r.manageCleanup(context.Background(), policy, status, pod, 1, &changed)

	if status.CleanupState != stateFailed || status.CleanupAttempts != 1 {
		t.Fatalf("stale report must fail the attempt: state=%q attempts=%d", status.CleanupState, status.CleanupAttempts)
	}
	if status.LastCleanupReport != nil {
		t.Fatal("a stale report must not be recorded")
	}
}

type staleLeaseApp struct{ cleanupApp }

func (a *staleLeaseApp) Cleanup(context.Context, appclient.Endpoint, appclient.CleanupRequest) (appclient.CleanupResult, error) {
	return appclient.CleanupResult{LeaseID: "some-older-lease", ReclaimedBytes: 1}, nil
}

func TestManageCleanupRejectsImpossibleNumbers(t *testing.T) {
	policy, pod, status := cleanupFixture()
	app := &cleanupApp{
		manifest: appclient.CleanupManifest{Generation: 1},
		result:   appclient.CleanupResult{CandidateBytes: 10, UnlinkedBytes: 5, HeldOpenBytes: 6},
	}
	r := &StorageCheckpointPolicyReconciler{App: app}
	changed := false
	r.manageCleanup(context.Background(), policy, status, pod, 1, &changed)
	if status.CleanupState != stateFailed {
		t.Fatalf("heldOpen > unlinked must fail: %q", status.CleanupState)
	}

	policy, pod, status = cleanupFixture()
	app = &cleanupApp{
		manifest: appclient.CleanupManifest{Generation: 1},
		result:   appclient.CleanupResult{CandidateBytes: -1, UnlinkedBytes: 5, HeldOpenBytes: 0, ReclaimedBytes: 5},
	}
	r = &StorageCheckpointPolicyReconciler{App: app}
	changed = false
	r.manageCleanup(context.Background(), policy, status, pod, 1, &changed)
	if status.CleanupState != stateFailed {
		t.Fatalf("negative candidate bytes must fail: %q", status.CleanupState)
	}
	if status.LastCleanupReport != nil {
		t.Fatal("an impossible report must not be recorded")
	}
}

func TestManageCleanupStopsAfterCap(t *testing.T) {
	policy, pod, status := cleanupFixture()
	status.CleanupState = stateFailed
	status.CleanupAttempts = maxCheckpointAttempts
	app := &cleanupApp{manifestErr: errors.New("backend down")}
	r := &StorageCheckpointPolicyReconciler{App: app}
	changed := false
	r.manageCleanup(context.Background(), policy, status, pod, 1, &changed)
	if len(app.sent) != 0 || status.CleanupAttempts != maxCheckpointAttempts {
		t.Fatalf("must stop at the cap: calls=%d attempts=%d", len(app.sent), status.CleanupAttempts)
	}
}

func TestVerifyReclamationUsesMeasuredDrop(t *testing.T) {
	status := &storagev1alpha1.StorageCheckpointPolicyStatus{
		CleanupState:            stateDone,
		CleanupUsageBeforeBytes: 1000,
		ObservedUsageBytes:      400,
		LastCleanupReport:       &storagev1alpha1.CleanupReport{ReclaimedBytes: 400},
	}
	changed := false
	verifyReclamation(status, &changed)
	if status.LastCleanupReport.ReclaimedBytes != 600 {
		t.Fatalf("reclaimed = %d, want the measured 600", status.LastCleanupReport.ReclaimedBytes)
	}

	// A later usage increase must not erase the measured drop.
	status.ObservedUsageBytes = 900
	verifyReclamation(status, &changed)
	if status.LastCleanupReport.ReclaimedBytes != 600 {
		t.Fatalf("reclaimed shrank to %d", status.LastCleanupReport.ReclaimedBytes)
	}
}

// TestVerifyReclamationAcceptsZeroReport checks the zero-reclamation liveness rule.
// The app can report zero reclaimed bytes.
// The controller must not wait for a Summary drop.
// It measures reclamation at zero.
// This prevents a Pod pause with no end.
// If the app reports more than zero, treat a flat Summary sample as stale.
// Keep waiting to measure reclamation.
func TestVerifyReclamationAcceptsZeroReport(t *testing.T) {
	zero := &storagev1alpha1.StorageCheckpointPolicyStatus{
		CleanupState:            stateDone,
		CleanupUsageBeforeBytes: 1000,
		ObservedUsageBytes:      1000,
		LastCleanupReport:       &storagev1alpha1.CleanupReport{ReclaimedBytes: 0},
	}
	changed := false
	verifyReclamation(zero, &changed)
	if !zero.CleanupMeasured || !changed {
		t.Fatal("a zero report with a flat reading must be measured at zero")
	}

	positive := &storagev1alpha1.StorageCheckpointPolicyStatus{
		CleanupState:            stateDone,
		CleanupUsageBeforeBytes: 1000,
		ObservedUsageBytes:      1000,
		LastCleanupReport:       &storagev1alpha1.CleanupReport{ReclaimedBytes: 400},
	}
	changed = false
	verifyReclamation(positive, &changed)
	if positive.CleanupMeasured {
		t.Fatal("a positive report with a flat reading must keep waiting for the drop")
	}
}

// TestCleanupLeaseIsStablePerGeneration ties the fencing token to Policy identity.
// The token uses the Policy UID and generation.
// Two Policies must not accept each other's reports.
// A retry for the same generation reuses the same token.
// The app can then replay a completed cleanup.
func TestCleanupLeaseIsStablePerGeneration(t *testing.T) {
	policy, pod, status := cleanupFixture()
	policy.UID = types.UID("policy-a")
	app := &cleanupApp{manifest: appclient.CleanupManifest{Generation: 1}}
	r := &StorageCheckpointPolicyReconciler{App: app}
	changed := false
	r.manageCleanup(context.Background(), policy, status, pod, 1, &changed)
	r.manageCleanup(context.Background(), policy, status, pod, 1, &changed)
	if len(app.sent) != 2 || app.sent[0].Lease.ID != "policy-a/1" || app.sent[1].Lease.ID != "policy-a/1" {
		t.Fatalf("leases = %+v, want the same policy-a/1 token twice", app.sent)
	}
}
