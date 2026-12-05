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

// Package checkpoint applies Section 9.2: a checkpoint is verified, or it did
// not happen. It holds no Kubernetes types so the six checks stay unit-testable.
package checkpoint

import (
	"fmt"
	"strings"

	"github.com/Ru0k3/MAYDAY/internal/appclient"
)

// Level is how far a checkpoint has been proven. Deletion needs LevelRestore.
type Level int

const (
	LevelNone Level = iota
	LevelTransport
	LevelMetadata
	LevelChecksum
	LevelReadback
	LevelRestore
)

func (l Level) String() string {
	switch l {
	case LevelTransport:
		return "transport"
	case LevelMetadata:
		return "metadata"
	case LevelChecksum:
		return "checksum"
	case LevelReadback:
		return "readback"
	case LevelRestore:
		return "restore"
	default:
		return "none"
	}
}

// AtLeast reports whether l proves at least want.
func (l Level) AtLeast(want Level) bool { return l >= want }

// Expect is what the controller asked for. A report for another generation or
// workload is not this checkpoint, however healthy it looks.
type Expect struct {
	Generation int64
	WorkloadID string
}

// Verify returns the highest level the report proves, or an error when the
// report contradicts the request. An in-progress report is (LevelNone, nil).
func Verify(status appclient.CheckpointStatus, expect Expect) (Level, error) {
	if status.State == "failed" {
		return LevelNone, fmt.Errorf("checkpoint generation %d failed: %s", status.Generation, status.Error)
	}
	if status.State != "done" {
		return LevelNone, nil
	}

	level := LevelTransport
	if status.Generation != expect.Generation {
		return level, fmt.Errorf("checkpoint generation %d, expected %d", status.Generation, expect.Generation)
	}
	if status.WorkloadID == "" || status.WorkloadID != expect.WorkloadID {
		return level, fmt.Errorf("checkpoint workload %q, expected %q", status.WorkloadID, expect.WorkloadID)
	}
	if !status.Verification.Uploaded {
		return level, fmt.Errorf("checkpoint generation %d is done but not uploaded", status.Generation)
	}
	if status.ObjectKey == "" || status.ManifestKey == "" || status.SizeBytes <= 0 {
		return level, fmt.Errorf("checkpoint generation %d has an incomplete manifest", status.Generation)
	}
	if !validChecksum(status.Checksum) {
		return level, fmt.Errorf("checkpoint generation %d has invalid checksum %q", status.Generation, status.Checksum)
	}
	level = LevelMetadata

	if status.Verification.SizeMatches && status.Verification.ChecksumMatches {
		level = LevelChecksum
	}
	if level >= LevelChecksum && status.Verification.ReadBack {
		level = LevelReadback
	}
	if level >= LevelReadback && status.Verification.AppConfirmed && status.Verification.CandidatesSafe {
		level = LevelRestore
	}
	return level, nil
}

// validChecksum accepts the sha256 form the contract uses.
func validChecksum(s string) bool {
	hex, ok := strings.CutPrefix(s, "sha256:")
	if !ok || len(hex) != 64 {
		return false
	}
	for _, c := range hex {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
