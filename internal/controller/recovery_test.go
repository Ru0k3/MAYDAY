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
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	storagev1alpha1 "github.com/Ru0k3/MAYDAY/api/v1alpha1"
	"github.com/Ru0k3/MAYDAY/internal/predict"
)

func TestBeginNewGeneration(t *testing.T) {
	done := &storagev1alpha1.StorageCheckpointPolicyStatus{
		CheckpointGeneration: 1, LastCheckpointGeneration: 1, CheckpointState: stateVerified,
		LastCleanupGeneration: 1, CleanupState: stateDone, CleanupMeasured: true,
	}
	if !beginNewGeneration(done, predict.LevelWarning) {
		t.Fatal("a new crisis after completed reclamation did not rotate the generation")
	}
	if done.CheckpointGeneration != 2 || done.CheckpointState != "" || done.CleanupState != "" {
		t.Fatalf("generation not reset: %+v", done)
	}
	if beginNewGeneration(&storagev1alpha1.StorageCheckpointPolicyStatus{CheckpointGeneration: 1}, predict.LevelCritical) {
		t.Fatal("rotated a generation that was never verified")
	}
	if beginNewGeneration(done, predict.LevelRecovery) {
		t.Fatal("rotated a generation outside Warning/Critical")
	}
}

func TestHoldIncompleteIntervention(t *testing.T) {
	inProgress := &storagev1alpha1.StorageCheckpointPolicyStatus{
		CheckpointGeneration: 1, CheckpointState: stateDone, LastCleanupGeneration: 0,
	}
	verified := &storagev1alpha1.StorageCheckpointPolicyStatus{
		CheckpointGeneration: 1, CheckpointState: stateVerified, LastCleanupGeneration: 1,
		CleanupState: stateDone, CleanupMeasured: true,
	}
	unmeasured := &storagev1alpha1.StorageCheckpointPolicyStatus{
		CheckpointGeneration: 1, CheckpointState: stateVerified, LastCleanupGeneration: 1,
		CleanupState: stateDone,
	}

	tests := []struct {
		name   string
		old    predict.Level
		next   predict.Level
		status *storagev1alpha1.StorageCheckpointPolicyStatus
		want   predict.Level
	}{
		{"flat reading during a checkpoint holds Critical", predict.LevelCritical, predict.LevelNormal, inProgress, predict.LevelCritical},
		{"flat reading during a checkpoint holds Warning", predict.LevelWarning, predict.LevelNotice, inProgress, predict.LevelWarning},
		{"escalation is never held", predict.LevelWarning, predict.LevelCritical, inProgress, predict.LevelCritical},
		{"verified and measured releases the hold", predict.LevelCritical, predict.LevelNormal, verified, predict.LevelNormal},
		{"cleanup not yet measured holds", predict.LevelCritical, predict.LevelNormal, unmeasured, predict.LevelCritical},
		{"no checkpoint requested releases the hold", predict.LevelWarning, predict.LevelNormal,
			&storagev1alpha1.StorageCheckpointPolicyStatus{}, predict.LevelNormal},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := holdIncompleteIntervention(tt.old, tt.next, tt.status); got != tt.want {
				t.Errorf("holdIncompleteIntervention(%s, %s) = %s, want %s", tt.old, tt.next, got, tt.want)
			}
		})
	}
}

func TestApplyRecovery(t *testing.T) {
	measured := &storagev1alpha1.StorageCheckpointPolicyStatus{
		CheckpointGeneration: 1, LastCleanupGeneration: 1,
		CleanupState: stateDone, CleanupMeasured: true,
	}
	started := metav1.NewTime(time.Now().Add(-recoverySettle - time.Second))

	tests := []struct {
		name    string
		old     predict.Level
		next    predict.Level
		status  *storagev1alpha1.StorageCheckpointPolicyStatus
		want    predict.Level
		entered bool
	}{
		{"verified cleanup enters recovery", predict.LevelCritical, predict.LevelNormal, measured, predict.LevelRecovery, true},
		{"warning can enter recovery", predict.LevelWarning, predict.LevelNotice, measured, predict.LevelRecovery, true},
		{"unmeasured cleanup does not", predict.LevelCritical, predict.LevelNormal,
			&storagev1alpha1.StorageCheckpointPolicyStatus{CheckpointGeneration: 1, LastCleanupGeneration: 1, CleanupState: stateDone},
			predict.LevelNormal, false},
		{"risk still present does not", predict.LevelCritical, predict.LevelWarning, measured, predict.LevelWarning, false},
		{"recovery settles to normal", predict.LevelRecovery, predict.LevelRecovery,
			&storagev1alpha1.StorageCheckpointPolicyStatus{RecoveryStartedAt: &started}, predict.LevelNormal, false},
		{"recovery holds inside the window", predict.LevelRecovery, predict.LevelRecovery, measured, predict.LevelRecovery, false},
		{"recovery escalates on new risk", predict.LevelRecovery, predict.LevelCritical, measured, predict.LevelCritical, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, entered := applyRecovery(tt.old, tt.next, tt.status, time.Now())
			if got != tt.want || entered != tt.entered {
				t.Errorf("applyRecovery(%s, %s) = (%s, %t), want (%s, %t)",
					tt.old, tt.next, got, entered, tt.want, tt.entered)
			}
		})
	}
}
