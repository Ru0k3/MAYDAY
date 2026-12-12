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
	"os"
	"testing"
	"time"
)

// Shared test fixtures.
const (
	testBasePath   = "/mayday"
	testPodUID     = "pod-uid"
	testImageName  = "a.jpg"
	testImageNameB = "b.jpg"
	testLeaseID    = "lease-1"
	// testFileContent and testFileContentB are the contents written
	// into the test image files.
	testFileContent  = "aaaa"
	testFileContentB = "bbbb"
)

func newTestApp(t *testing.T) (*app, *httptest.Server) {
	t.Helper()
	a := &app{
		basePath:    testBasePath,
		dir:         t.TempDir(),
		every:       5 * time.Millisecond,
		size:        1 << 10,
		block:       make([]byte, 1<<10),
		maxInflight: 1,
		uploads:     map[string]int{},
	}
	go a.fill()
	srv := httptest.NewServer(a.routes())
	t.Cleanup(srv.Close)
	return a, srv
}

func countFiles(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func post(t *testing.T, url string) *http.Response {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"incidentId": "inc-1"})
	resp, err := http.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// closeBody checks the error from closing a test response body.
func closeBody(t *testing.T, resp *http.Response) {
	t.Helper()
	if err := resp.Body.Close(); err != nil {
		t.Errorf("close response body: %v", err)
	}
}

func get(t *testing.T, url string) int {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	closeBody(t, resp)
	return resp.StatusCode
}

func TestPauseStopsFillAndKeepsLiveness(t *testing.T) {
	a, srv := newTestApp(t)

	eventually(t, "the first image", func() bool { return countFiles(t, a.dir) > 0 })

	resp := post(t, srv.URL+"/mayday/pause")
	closeBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pause = %d, want 200", resp.StatusCode)
	}

	if got := get(t, srv.URL+"/readyz"); got != http.StatusServiceUnavailable {
		t.Errorf("readyz while paused = %d, want 503", got)
	}
	if got := get(t, srv.URL+"/healthz"); got != http.StatusOK {
		t.Errorf("healthz while paused = %d, want 200", got)
	}

	// Let any in-flight write finish, then confirm the fill has stopped.
	time.Sleep(50 * time.Millisecond)
	stopped := countFiles(t, a.dir)
	time.Sleep(100 * time.Millisecond)
	if grew := countFiles(t, a.dir); grew != stopped {
		t.Errorf("fill continued while paused: %d -> %d files", stopped, grew)
	}

	// Idempotent: a retried pause is still a success.
	resp = post(t, srv.URL+"/mayday/pause")
	closeBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("repeated pause = %d, want 200", resp.StatusCode)
	}

	resp = post(t, srv.URL+"/mayday/resume")
	closeBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resume = %d, want 200", resp.StatusCode)
	}
	if got := get(t, srv.URL+"/readyz"); got != http.StatusOK {
		t.Errorf("readyz after resume = %d, want 200", got)
	}

	eventually(t, "the fill to resume", func() bool { return countFiles(t, a.dir) > stopped })
}
