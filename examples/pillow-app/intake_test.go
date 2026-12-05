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
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRampLimit(t *testing.T) {
	for _, tc := range []struct {
		max, step, want int
	}{
		{4, 0, 1}, {4, 1, 2}, {4, 2, 4}, {4, 3, 4}, {1, 0, 1}, {1, 1, 1},
	} {
		if got := rampLimit(tc.max, tc.step); got != tc.want {
			t.Errorf("rampLimit(%d, %d) = %d, want %d", tc.max, tc.step, got, tc.want)
		}
	}
}

// currentLimit is the admission limit the next job would see.
func (a *app) currentLimit() int {
	a.intakeMu.Lock()
	defer a.intakeMu.Unlock()
	if a.rampActive {
		return rampLimit(a.maxInflight, a.rampStep)
	}
	return a.maxInflight
}

func admits(a *app, n int) bool {
	got := 0
	for i := 0; i < n; i++ {
		if a.admit() {
			got++
		}
	}
	for i := 0; i < got; i++ {
		a.release()
	}
	return got == n
}

func TestResumeRampsIntake(t *testing.T) {
	a := &app{maxInflight: 4, rampHold: 40 * time.Millisecond}
	a.startRamp()

	if !admits(a, 1) || admits(a, 2) {
		t.Fatalf("first ramp step admitted wrong count (limit=%d)", a.currentLimit())
	}
	eventually(t, "the ramp's half step", func() bool { return a.currentLimit() == 2 })
	if !admits(a, 2) || admits(a, 4) {
		t.Fatalf("half step admitted wrong count (limit=%d)", a.currentLimit())
	}
	eventually(t, "the ramp's full step", func() bool { return a.currentLimit() == 4 })
	if !admits(a, 4) {
		t.Fatalf("full step admitted wrong count (limit=%d)", a.currentLimit())
	}
}

func TestPauseCancelsRamp(t *testing.T) {
	a := &app{maxInflight: 4, rampHold: time.Hour}
	a.startRamp()
	a.stopRamp()

	if a.currentLimit() != 4 {
		t.Fatalf("limit after cancel = %d, want the full %d", a.currentLimit(), a.maxInflight)
	}
	time.Sleep(20 * time.Millisecond)
	if a.currentLimit() != 4 {
		t.Fatalf("a cancelled ramp advanced: limit=%d", a.currentLimit())
	}
}

func newIntakeApp(t *testing.T) (*app, *httptest.Server) {
	t.Helper()
	a := &app{
		basePath:    "/mayday",
		dir:         t.TempDir(),
		size:        1 << 10,
		block:       make([]byte, 1<<10),
		maxInflight: 2,
		uploads:     map[string]int{},
	}
	srv := httptest.NewServer(a.routes())
	t.Cleanup(srv.Close)
	return a, srv
}

func upload(t *testing.T, url, key string) *http.Response {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"jobId": key})
	req, err := http.NewRequest(http.MethodPost, url+"/mayday/upload", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Idempotency-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestUploadShedsWhilePaused(t *testing.T) {
	a, srv := newIntakeApp(t)
	resp := post(t, srv.URL+"/mayday/pause", "inc-1")
	resp.Body.Close()

	resp = upload(t, srv.URL, "job-1")
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("upload while paused = %d, want 503", resp.StatusCode)
	}
	if got := resp.Header.Get("Retry-After"); got == "" {
		t.Error("503 did not carry Retry-After")
	}
	if files := countFiles(t, a.dir); files != 0 {
		t.Errorf("paused upload wrote %d files", files)
	}
}

func TestUploadReplaysIdempotencyKey(t *testing.T) {
	a, srv := newIntakeApp(t)

	resp := upload(t, srv.URL, "job-7")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d, want 200", resp.StatusCode)
	}
	if files := countFiles(t, a.dir); files != 1 {
		t.Fatalf("files after upload = %d, want 1", files)
	}

	resp = upload(t, srv.URL, "job-7")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replayed upload = %d, want 200", resp.StatusCode)
	}
	if files := countFiles(t, a.dir); files != 1 {
		t.Errorf("replayed upload wrote again: %d files", files)
	}
}

func TestAdmissionRefusesAtTheLimit(t *testing.T) {
	a := &app{maxInflight: 1}
	if !a.admit() {
		t.Fatal("first admission refused")
	}
	if a.admit() {
		t.Fatal("second admission passed a limit of 1")
	}
	a.release()
	if !a.admit() {
		t.Fatal("admission refused after release")
	}
	a.release()
}
