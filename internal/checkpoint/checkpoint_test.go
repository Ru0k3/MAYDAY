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

package checkpoint

import (
	"testing"

	"github.com/Ru0k3/MAYDAY/internal/appclient"
)

const goodChecksum = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func done() appclient.CheckpointStatus {
	return appclient.CheckpointStatus{
		State:       "done",
		Generation:  3,
		WorkloadID:  "pod-uid",
		ObjectKey:   "checkpoints/3.tar",
		ManifestKey: "checkpoints/3.json",
		SizeBytes:   1024,
		Checksum:    goodChecksum,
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

func TestVerifyLevels(t *testing.T) {
	expect := Expect{Generation: 3, WorkloadID: "pod-uid"}

	tests := []struct {
		name  string
		mut   func(*appclient.CheckpointStatus)
		want  Level
		isErr bool
	}{
		{"fully verified", func(*appclient.CheckpointStatus) {}, LevelRestore, false},
		{"in progress", func(s *appclient.CheckpointStatus) { s.State = "uploading" }, LevelNone, false},
		{"failed", func(s *appclient.CheckpointStatus) { s.State = "failed"; s.Error = "s3 down" }, LevelNone, true},
		{"upload not proven", func(s *appclient.CheckpointStatus) { s.Verification.Uploaded = false }, LevelTransport, true},
		{"wrong generation", func(s *appclient.CheckpointStatus) { s.Generation = 4 }, LevelTransport, true},
		{"wrong workload", func(s *appclient.CheckpointStatus) { s.WorkloadID = "other" }, LevelTransport, true},
		{"missing object key", func(s *appclient.CheckpointStatus) { s.ObjectKey = "" }, LevelTransport, true},
		{"zero size", func(s *appclient.CheckpointStatus) { s.SizeBytes = 0 }, LevelTransport, true},
		{"bad checksum", func(s *appclient.CheckpointStatus) { s.Checksum = "md5:abc" }, LevelTransport, true},
		{"metadata only", func(s *appclient.CheckpointStatus) {
			s.Verification.SizeMatches = false
			s.Verification.ChecksumMatches = false
			s.Verification.ReadBack = false
		}, LevelMetadata, false},
		{"checksum only", func(s *appclient.CheckpointStatus) { s.Verification.ReadBack = false }, LevelChecksum, false},
		{"readback only", func(s *appclient.CheckpointStatus) { s.Verification.AppConfirmed = false }, LevelReadback, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status := done()
			tt.mut(&status)
			got, err := Verify(status, expect)
			if (err != nil) != tt.isErr {
				t.Fatalf("Verify error = %v, want error = %v", err, tt.isErr)
			}
			if got != tt.want {
				t.Errorf("Verify level = %v (%s), want %v (%s)", got, got, tt.want, tt.want)
			}
		})
	}
}

func TestLevelOrdering(t *testing.T) {
	if !LevelRestore.AtLeast(LevelReadback) || LevelMetadata.AtLeast(LevelReadback) {
		t.Fatal("verification levels are not ordered")
	}
}

func TestValidChecksum(t *testing.T) {
	for _, s := range []string{goodChecksum} {
		if !validChecksum(s) {
			t.Errorf("validChecksum(%q) = false", s)
		}
	}
	for _, s := range []string{"", "sha256:", "sha256:xyz", "sha1:" + goodChecksum[7:]} {
		if validChecksum(s) {
			t.Errorf("validChecksum(%q) = true", s)
		}
	}
}
