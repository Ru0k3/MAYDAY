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
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ru0k3/MAYDAY/internal/appclient"
)

func checkpointApp(t *testing.T) *app {
	t.Helper()
	return &app{
		basePath:    testBasePath,
		dir:         t.TempDir(),
		every:       0,
		size:        1024,
		podUID:      testPodUID,
		checkpoints: map[int64]appclient.CheckpointStatus{},
	}
}

func TestListFilesAndWriteTar(t *testing.T) {
	a := checkpointApp(t)
	if err := os.WriteFile(filepath.Join(a.dir, "a.jpg"), make([]byte, 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.dir, "b.jpg"), make([]byte, 512), 0o644); err != nil {
		t.Fatal(err)
	}

	entries, size, err := listFiles(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}

	var buf bytes.Buffer
	if err := writeTar(&buf, a.dir, entries, nil); err != nil {
		t.Fatal(err)
	}
	if int64(buf.Len()) != size {
		t.Fatalf("tar size = %d, listed size = %d", buf.Len(), size)
	}

	tr := tar.NewReader(&buf)
	var got []tarEntry
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, tarEntry{name: hdr.Name, size: hdr.Size})
	}
	if len(got) != len(entries) {
		t.Fatalf("tar entries = %d, want %d", len(got), len(entries))
	}
	for i := range entries {
		if got[i].name != entries[i].name || got[i].size != entries[i].size {
			t.Errorf("entry %d = %+v, want %+v", i, got[i], entries[i])
		}
	}
}

func TestCheckpointRejectsBadGeneration(t *testing.T) {
	a := checkpointApp(t)
	body := strings.NewReader(`{"incidentId":"i","generation":0}`)
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mayday/checkpoint", body))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestCheckpointFailsWhenNotDraining(t *testing.T) {
	a := checkpointApp(t)
	if err := os.WriteFile(filepath.Join(a.dir, "a.jpg"), make([]byte, 128), 0o644); err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(appclient.CheckpointRequest{IncidentID: "i", Generation: 1})
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mayday/checkpoint", bytes.NewReader(body)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}

	eventually(t, "the checkpoint to fail", func() bool {
		return a.checkpointStatus(1).State == stateFailed
	})
	if got := a.checkpointStatus(1).Error; !strings.Contains(got, "not draining") {
		t.Fatalf("error = %q, want a draining error", got)
	}
}

func TestCheckpointReplaysKnownGeneration(t *testing.T) {
	a := checkpointApp(t)
	known := appclient.CheckpointStatus{State: stateDone, Generation: 5, WorkloadID: testPodUID}
	a.checkpoints[5] = known

	body, _ := json.Marshal(appclient.CheckpointRequest{IncidentID: "i", Generation: 5})
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mayday/checkpoint", bytes.NewReader(body)))

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	var got appclient.CheckpointStatus
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got != known {
		t.Fatalf("replayed status = %+v, want %+v", got, known)
	}
}

func TestCheckpointRerunsFailedGeneration(t *testing.T) {
	a := checkpointApp(t)
	a.checkpoints[5] = appclient.CheckpointStatus{
		State: stateFailed, Generation: 5, WorkloadID: testPodUID, Error: "s3 blip",
	}

	body, _ := json.Marshal(appclient.CheckpointRequest{IncidentID: "i", Generation: 5})
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mayday/checkpoint", bytes.NewReader(body)))

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	var got appclient.CheckpointStatus
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.State != "pending" {
		t.Fatalf("state = %q, want pending: a failed generation must re-run, not replay", got.State)
	}
	// The app does not drain. Thus, the re-run fails again.
	// It reports the new error, not the old error.
	eventually(t, "the re-run to fail", func() bool {
		return a.checkpointStatus(5).State == stateFailed
	})
	if got := a.checkpointStatus(5).Error; !strings.Contains(got, "not draining") {
		t.Fatalf("error = %q, want a draining error from the re-run", got)
	}
}
