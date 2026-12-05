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

// CheckpointRequest asks the app to create checkpoint generation. The app
// holds its own S3 credentials; the controller never sends them.
type CheckpointRequest struct {
	IncidentID string `json:"incidentId"`
	Generation int64  `json:"generation"`
	Bucket     string `json:"bucket,omitempty"`
	Endpoint   string `json:"endpoint,omitempty"`
}

// Verification records how far the checkpoint has been proven, from a transport
// acknowledgement up to an application-confirmed read-back (Section 9.2).
type Verification struct {
	Uploaded        bool `json:"uploaded"`
	SizeMatches     bool `json:"sizeMatches"`
	ChecksumMatches bool `json:"checksumMatches"`
	ReadBack        bool `json:"readBack"`
	AppConfirmed    bool `json:"appConfirmed"`
	CandidatesSafe  bool `json:"candidatesSafe"`
}

// CheckpointStatus is the app's replayable answer for one generation. Long
// work is asynchronous, so the controller polls this and never holds a request
// open.
type CheckpointStatus struct {
	State        string       `json:"state"` // pending|creating|uploading|verifying|done|failed
	IncidentID   string       `json:"incidentId,omitempty"`
	Generation   int64        `json:"generation"`
	WorkloadID   string       `json:"workloadId,omitempty"`
	ObjectKey    string       `json:"objectKey,omitempty"`
	ManifestKey  string       `json:"manifestKey,omitempty"`
	SizeBytes    int64        `json:"sizeBytes,omitempty"`
	Checksum     string       `json:"checksum,omitempty"`
	CreatedAt    time.Time    `json:"createdAt,omitempty"`
	Verification Verification `json:"verification"`
	Error        string       `json:"error,omitempty"`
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

// Checkpoint begins a generation, or reports its status if it already began.
func (c *Client) Checkpoint(ctx context.Context, ep Endpoint, req CheckpointRequest) (CheckpointStatus, error) {
	var status CheckpointStatus
	if err := c.postJSON(ctx, ep, "checkpoint", req, &status); err != nil {
		return CheckpointStatus{}, err
	}
	return status, nil
}

func (c *Client) post(ctx context.Context, ep Endpoint, action, incidentID string) error {
	return c.postJSON(ctx, ep, action, incident{IncidentID: incidentID}, nil)
}

// postJSON encodes req, posts it to action, and decodes a 2xx response into out
// when out is non-nil.
func (c *Client) postJSON(ctx context.Context, ep Endpoint, action string, req any, out any) error {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(req); err != nil {
		return err
	}

	url := ep.URL(action)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &body)
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("%s returned %s", url, resp.Status)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s: decode response: %w", url, err)
	}
	return nil
}
