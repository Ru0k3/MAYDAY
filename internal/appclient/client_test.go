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

// Shared test fixture: the Pod IP used in endpoint URLs.
const testPodIP = "10.0.0.1"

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

// serverEndpoint turns an httptest server URL into an Endpoint.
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
