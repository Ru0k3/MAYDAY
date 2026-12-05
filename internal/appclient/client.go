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

// Package appclient speaks the application contract from Section 11. It is
// plain HTTP: no Kubernetes imports, and every call has a timeout.
package appclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Endpoint is one Pod's contract listener.
type Endpoint struct {
	PodIP    string
	Port     int32
	BasePath string
}

// URL joins the base path and action without doubling slashes.
func (e Endpoint) URL(action string) string {
	base := strings.TrimRight(e.BasePath, "/")
	return fmt.Sprintf("http://%s:%d%s/%s", e.PodIP, e.Port, base, action)
}

// Client calls the application endpoints. HTTP is exposed so tests can inject
// a transport; New sets a timeout.
type Client struct {
	HTTP *http.Client
}

// New returns a client whose every request is bounded by timeout.
func New(timeout time.Duration) *Client {
	return &Client{HTTP: &http.Client{Timeout: timeout}}
}

type incident struct {
	IncidentID string `json:"incidentId"`
}

// Pause flips the app's draining flag. The call is idempotent; incidentID lets
// the app deduplicate a retried request.
func (c *Client) Pause(ctx context.Context, ep Endpoint, incidentID string) error {
	return c.post(ctx, ep, "pause", incidentID)
}

// Resume clears the draining flag and lets the app start its own ramp.
func (c *Client) Resume(ctx context.Context, ep Endpoint, incidentID string) error {
	return c.post(ctx, ep, "resume", incidentID)
}

func (c *Client) post(ctx context.Context, ep Endpoint, action, incidentID string) error {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(incident{IncidentID: incidentID}); err != nil {
		return err
	}

	url := ep.URL(action)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s returned %s", url, resp.Status)
	}
	return nil
}
