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
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	storagev1alpha1 "github.com/Ru0k3/MAYDAY/api/v1alpha1"
	"github.com/Ru0k3/MAYDAY/internal/appclient"
	"github.com/Ru0k3/MAYDAY/internal/predict"
)

type checkpointApp struct {
	status appclient.CheckpointStatus
	err    error
	calls  int
}

func (a *checkpointApp) Pause(context.Context, appclient.Endpoint, string) error  { return nil }
func (a *checkpointApp) Resume(context.Context, appclient.Endpoint, string) error { return nil }
func (a *checkpointApp) Checkpoint(_ context.Context, _ appclient.Endpoint, req appclient.CheckpointRequest) (appclient.CheckpointStatus, error) {
	a.calls++
	status := a.status
	status.Generation = req.Generation
	return status, a.err
}

func (a *checkpointApp) CleanupCandidates(_ context.Context, _ appclient.Endpoint, gen int64) (appclient.CleanupManifest, error) {
	return appclient.CleanupManifest{Generation: gen}, nil
}

func (a *checkpointApp) Cleanup(_ context.Context, _ appclient.Endpoint, req appclient.CleanupRequest) (appclient.CleanupResult, error) {
	return appclient.CleanupResult{LeaseID: req.Lease.ID}, nil
}

func verifiedStatus(workloadID string) appclient.CheckpointStatus {
	return appclient.CheckpointStatus{
		State:       stateDone,
		WorkloadID:  workloadID,
		ObjectKey:   "checkpoints/1.tar",
		ManifestKey: "checkpoints/1.json",
		SizeBytes:   4096,
		Checksum:    "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Verification: appclient.Verification{
			Uploaded:        true,
			SizeMatches:     true,
			ChecksumMatches: true,
			ReadBack:        true,
			AppConfirmed:    true,
			CandidatesSafe:  true,
		},
	}
}

func checkpointFixture() (*storagev1alpha1.StorageCheckpointPolicy, corev1.Pod, *storagev1alpha1.StorageCheckpointPolicyStatus) {
	policy := &storagev1alpha1.StorageCheckpointPolicy{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID("policy-uid")},
		Spec: storagev1alpha1.StorageCheckpointPolicySpec{
			AppEndpoint: storagev1alpha1.AppEndpoint{Port: 8080, BasePath: testBasePath},
			Storage:     storagev1alpha1.StorageRef{Bucket: "bucket", Endpoint: "http://rgw:7480"},
		},
	}
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testAppName, UID: types.UID(testPodUID)},
		Status:     corev1.PodStatus{PodIP: testPodIP},
	}
	return policy, pod, &storagev1alpha1.StorageCheckpointPolicyStatus{}
}

func TestManageCheckpointVerifies(t *testing.T) {
	policy, pod, status := checkpointFixture()
	app := &checkpointApp{status: verifiedStatus(testPodUID)}
	r := &StorageCheckpointPolicyReconciler{App: app}

	changed := false
	r.manageCheckpoint(context.Background(), policy, status, pod, predict.LevelCritical, &changed)

	if !changed {
		t.Fatal("status was not marked changed")
	}
	if status.CheckpointState != stateVerified || status.LastCheckpointGeneration != 1 || status.CheckpointLevel != "restore" {
		t.Fatalf("status = %+v, want verified generation 1 at restore", status)
	}
	if app.calls != 1 {
		t.Fatalf("calls = %d, want 1", app.calls)
	}

	// The controller must not request a verified generation again.
	app.calls = 0
	changed = false
	r.manageCheckpoint(context.Background(), policy, status, pod, predict.LevelCritical, &changed)
	if app.calls != 0 || changed {
		t.Fatalf("verified generation was requested again: calls=%d changed=%v", app.calls, changed)
	}
}

func TestManageCheckpointRejectsWrongWorkload(t *testing.T) {
	policy, pod, status := checkpointFixture()
	app := &checkpointApp{status: verifiedStatus("someone-else")}
	r := &StorageCheckpointPolicyReconciler{App: app}

	changed := false
	r.manageCheckpoint(context.Background(), policy, status, pod, predict.LevelCritical, &changed)

	if status.CheckpointState != stateFailed || !strings.Contains(status.CheckpointError, "workload") {
		t.Fatalf("status = %+v, want a workload rejection", status)
	}
	if status.LastCheckpointGeneration != 0 {
		t.Fatal("a rejected checkpoint was published as verified")
	}
}

func TestManageCheckpointCapsAttempts(t *testing.T) {
	policy, pod, status := checkpointFixture()
	app := &checkpointApp{err: errors.New("s3 unreachable")}
	r := &StorageCheckpointPolicyReconciler{App: app}

	for range maxCheckpointAttempts + 2 {
		changed := false
		r.manageCheckpoint(context.Background(), policy, status, pod, predict.LevelCritical, &changed)
	}
	if app.calls != maxCheckpointAttempts {
		t.Fatalf("calls = %d, want the cap %d", app.calls, maxCheckpointAttempts)
	}
	if status.CheckpointAttempts != maxCheckpointAttempts {
		t.Fatalf("attempts = %d, want %d", status.CheckpointAttempts, maxCheckpointAttempts)
	}
}

func TestManageCheckpointOnlyWhenActing(t *testing.T) {
	policy, pod, status := checkpointFixture()
	app := &checkpointApp{status: verifiedStatus(testPodUID)}
	r := &StorageCheckpointPolicyReconciler{App: app}

	for _, level := range []predict.Level{predict.LevelNormal, predict.LevelNotice, predict.LevelRecovery} {
		changed := false
		r.manageCheckpoint(context.Background(), policy, status, pod, level, &changed)
	}
	if app.calls != 0 {
		t.Fatalf("checkpoint requested below Warning: %d calls", app.calls)
	}

	changed := false
	r.manageCheckpoint(context.Background(), policy, status, pod, predict.LevelWarning, &changed)
	if app.calls != 1 {
		t.Fatalf("checkpoint not requested at Warning: %d calls", app.calls)
	}
}
