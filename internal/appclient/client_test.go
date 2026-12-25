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

package appclient

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"
)

// These fixtures are shared test values.
// testPodIP is the Pod IP in endpoint URLs.
// testBaseDir is the base directory for cleanup-root checks.
// testRootDir is one root under testBaseDir.
const (
	testPodIP    = "10.0.0.1"
	testBaseDir  = "/data"
	testRootDir  = "/data/output"
	testCacheRel = "cache/x.jpg"
	testOutRel   = "output/x.jpg"
)

func TestEndpointURL(t *testing.T) {
	tests := []struct {
		name string
		ep   Endpoint
		want string
	}{
		{"base path", Endpoint{PodIP: testPodIP, Port: 8080, BasePath: "/mayday"}, "http://10.0.0.1:8080/mayday/pause"},
		{"trailing slash", Endpoint{PodIP: testPodIP, Port: 8080, BasePath: "/mayday/"}, "http://10.0.0.1:8080/mayday/pause"},
		{"empty base", Endpoint{PodIP: testPodIP, Port: 8080}, "http://10.0.0.1:8080/pause"},
		{"root base", Endpoint{PodIP: testPodIP, Port: 8080, BasePath: "/"}, "http://10.0.0.1:8080/pause"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.ep.URL("pause"); got != tt.want {
				t.Errorf("URL = %q, want %q", got, tt.want)
			}
		})
	}
}

// serverEndpoint converts an httptest server URL to an Endpoint.
func serverEndpoint(t *testing.T, raw string) Endpoint {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return Endpoint{PodIP: host, Port: int32(n)}
}

func TestCandidateUnderRoots(t *testing.T) {
	tests := []struct {
		name    string
		roots   []string
		baseDir string
		path    string
		want    bool
	}{
		{"no roots means no bound", nil, testBaseDir, testCacheRel, true},
		{"empty roots means no bound", []string{}, testBaseDir, testCacheRel, true},
		{"inside a root", []string{testRootDir}, testBaseDir, testOutRel, true},
		{"exactly the root", []string{testRootDir}, testBaseDir, "output", true},
		{"outside the roots", []string{testRootDir}, testBaseDir, testCacheRel, false},
		{"sibling with a shared prefix is outside", []string{testRootDir}, testBaseDir, "output2/x.jpg", false},
		{"second root matches", []string{testRootDir, "/data/cache"}, testBaseDir, testCacheRel, true},
		{"empty root entry is skipped", []string{"", testRootDir}, testBaseDir, testOutRel, true},
		{"dot-dot that escapes the root is outside", []string{testRootDir}, testBaseDir, "output/../../etc/passwd", false},
		{"trailing slash on the root still matches", []string{"/data/output/"}, testBaseDir, testOutRel, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CandidateUnderRoots(tt.roots, tt.baseDir, tt.path); got != tt.want {
				t.Errorf("CandidateUnderRoots(%v, %q, %q) = %v, want %v", tt.roots, tt.baseDir, tt.path, got, tt.want)
			}
		})
	}
}

func TestPauseAndResume(t *testing.T) {
	type call struct {
		method string
		path   string
		id     string
	}
	var calls []call

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body incident
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls = append(calls, call{method: r.Method, path: r.URL.Path, id: body.IncidentID})
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(time.Second)
	ep := serverEndpoint(t, srv.URL)

	if err := client.Pause(context.Background(), ep, "inc-1"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := client.Resume(context.Background(), ep, "inc-1"); err != nil {
		t.Fatalf("Resume: %v", err)
	}

	want := []call{
		{method: http.MethodPost, path: "/pause", id: "inc-1"},
		{method: http.MethodPost, path: "/resume", id: "inc-1"},
	}
	if len(calls) != len(want) {
		t.Fatalf("got %d calls, want %d", len(calls), len(want))
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("call %d = %+v, want %+v", i, calls[i], want[i])
		}
	}
}

func TestNon2xxIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "pausing", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	err := New(time.Second).Pause(context.Background(), serverEndpoint(t, srv.URL), "inc")
	if err == nil {
		t.Fatal("expected an error for 503")
	}
}

func TestTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	err := New(10*time.Millisecond).Pause(context.Background(), serverEndpoint(t, srv.URL), "inc")
	if err == nil {
		t.Fatal("expected a timeout error")
	}
}

// A hanging pause must fail at the pause and resume bound.
// It must not wait for the shared client timeout.
// The controller short retry then stays in the margin.
func TestPauseTimeoutBound(t *testing.T) {
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))
	defer srv.Close()
	defer close(done)

	start := time.Now()
	err := New(30*time.Second).Pause(context.Background(), serverEndpoint(t, srv.URL), "inc")
	if err == nil {
		t.Fatal("expected a timeout error")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("pause took %s, want about %s", elapsed, pauseResumeTimeout)
	}
}
