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

// Package appclient speaks the application contract in Section 11.
// It uses plain HTTP. It imports no Kubernetes packages.
// Each call has a timeout.
package appclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// Endpoint identifies one Pod contract listener.
type Endpoint struct {
	PodIP    string
	Port     int32
	BasePath string
}

// URL joins the base path and action without duplicate slashes.
func (e Endpoint) URL(action string) string {
	base := strings.TrimRight(e.BasePath, "/")
	return fmt.Sprintf("http://%s:%d%s/%s", e.PodIP, e.Port, base, action)
}

// Client calls the application endpoints.
// Tests can inject a transport through HTTP. New sets a timeout.
type Client struct {
	HTTP *http.Client
}

// New returns a client. The timeout bounds each request.
func New(timeout time.Duration) *Client {
	return &Client{HTTP: &http.Client{Timeout: timeout}}
}

type incident struct {
	IncidentID string `json:"incidentId"`
}

// CheckpointRequest asks the app to create a checkpoint generation.
// The app holds its own S3 credentials.
// The controller never sends these credentials.
type CheckpointRequest struct {
	IncidentID string `json:"incidentId"`
	Generation int64  `json:"generation"`
	Bucket     string `json:"bucket,omitempty"`
	Endpoint   string `json:"endpoint,omitempty"`
}

// Verification records the proven checkpoint level.
// The level ranges from a transport acknowledgement to app-confirmed
// read-back. See Section 9.2.
type Verification struct {
	Uploaded        bool `json:"uploaded"`
	SizeMatches     bool `json:"sizeMatches"`
	ChecksumMatches bool `json:"checksumMatches"`
	ReadBack        bool `json:"readBack"`
	AppConfirmed    bool `json:"appConfirmed"`
	CandidatesSafe  bool `json:"candidatesSafe"`
}

// CheckpointStatus is the replayable app answer for one generation.
// Long work runs asynchronously. The controller polls this status.
// It never holds a request open.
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

// pauseResumeTimeout bounds one pause or resume call.
// A healthy pause flips a flag. Live measurement shows a time under 1ms.
// A 2s bound gives a slow, healthy app enough time.
// A hanging app fails fast.
// The controller short retry then stays in the decision margin.
// Checkpoint and cleanup keep longer bounds.
const pauseResumeTimeout = 2 * time.Second

// Pause sets the app draining flag. The call is idempotent.
// The incidentID lets the app deduplicate a retried request.
func (c *Client) Pause(ctx context.Context, ep Endpoint, incidentID string) error {
	ctx, cancel := context.WithTimeout(ctx, pauseResumeTimeout)
	defer cancel()
	return c.post(ctx, ep, "pause", incidentID)
}

// Resume clears the draining flag. The app then starts its own ramp.
func (c *Client) Resume(ctx context.Context, ep Endpoint, incidentID string) error {
	ctx, cancel := context.WithTimeout(ctx, pauseResumeTimeout)
	defer cancel()
	return c.post(ctx, ep, "resume", incidentID)
}

// CleanupCandidate is one deletion item from the application.
// See Section 10.2. An old file alone is never a candidate.
// A large file alone is never a candidate.
type CleanupCandidate struct {
	CleanupID        string `json:"cleanupId"`
	WorkloadID       string `json:"workloadId,omitempty"`
	Path             string `json:"path"`
	Classification   string `json:"classification"`
	SizeBytes        int64  `json:"sizeBytes"`
	Generation       int64  `json:"generation"`
	DependencyStatus string `json:"dependencyStatus"`
	Approved         bool   `json:"approved"`
}

// CleanupManifest is the app candidate list for one checkpoint generation.
type CleanupManifest struct {
	Generation int64 `json:"generation"`
	// BaseDir is the absolute directory for candidate paths.
	// Candidate paths are relative to BaseDir.
	// The controller checks root membership before approval.
	// BaseDir is empty if the app does not report it.
	// The controller then cannot check root membership.
	// App-side enforcement is then the only bound.
	// This behavior matches the earlier behavior.
	BaseDir    string             `json:"baseDir,omitempty"`
	Candidates []CleanupCandidate `json:"candidates"`
}

// CandidateUnderRoots reports whether a candidate path is inside a cleanup
// root. The path is relative to the app. The roots come from the Policy.
// An empty root list means no Policy bound.
// The function then allows every path.
// The base directory must be absolute.
// A relative base directory resolves against nothing.
// It never matches an absolute root.
// Callers must check the base directory first.
func CandidateUnderRoots(roots []string, baseDir, path string) bool {
	if len(roots) == 0 {
		return true
	}
	resolved := filepath.Join(baseDir, path)
	for _, root := range roots {
		if root == "" {
			continue
		}
		clean := filepath.Clean(root)
		if resolved == clean || strings.HasPrefix(resolved, clean+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// CleanupLease freezes the candidate set during cleanup.
// Deletion aborts if the lease expires. See Section 10.3.
type CleanupLease struct {
	ID         string    `json:"id"`
	ExpiresAt  time.Time `json:"expiresAt"`
	Generation int64     `json:"generation"`
}

// CleanupRequest asks the app to run cleanup under a lease.
type CleanupRequest struct {
	IncidentID string             `json:"incidentId"`
	Lease      CleanupLease       `json:"lease"`
	Candidates []CleanupCandidate `json:"candidates"`
	// Roots lists the Policy cleanup roots for app enforcement.
	// The controller also checks root membership itself.
	// It checks membership when the manifest reports a base directory.
	// See CleanupManifest.BaseDir.
	// Without a reported base directory, app enforcement is the only bound.
	// Only a sidecar can bound an app that lies about both.
	// See docs/BUILD-NOTES.md, step 7.
	Roots []string `json:"roots,omitempty"`
}

// CleanupResult is the four-number reclamation report. See Section 10.6.
type CleanupResult struct {
	LeaseID        string `json:"leaseId"`
	CandidateBytes int64  `json:"candidateBytes"`
	UnlinkedBytes  int64  `json:"unlinkedBytes"`
	HeldOpenBytes  int64  `json:"heldOpenBytes"`
	ReclaimedBytes int64  `json:"reclaimedBytes"`
}

// Checkpoint starts a checkpoint generation.
// It reports the status if the generation already started.
func (c *Client) Checkpoint(ctx context.Context, ep Endpoint, req CheckpointRequest) (CheckpointStatus, error) {
	var status CheckpointStatus
	if err := postJSON(ctx, c.HTTP, ep, "checkpoint", req, &status); err != nil {
		return CheckpointStatus{}, err
	}
	return status, nil
}

// CleanupCandidates fetches the app candidate manifest for a generation.
func (c *Client) CleanupCandidates(ctx context.Context, ep Endpoint, generation int64) (CleanupManifest, error) {
	var manifest CleanupManifest
	url := fmt.Sprintf("%s?generation=%d", ep.URL("cleanupcandidates"), generation)
	if err := c.getJSON(ctx, url, &manifest); err != nil {
		return CleanupManifest{}, err
	}
	return manifest, nil
}

// cleanupTimeout must exceed the tombstone grace period plus the delete pass.
// The controller lease lasts two minutes.
// The system replays a timed-out cleanup. It does not repeat the cleanup.
const cleanupTimeout = 90 * time.Second

// Cleanup asks the app to run cleanup under a lease.
// It returns the cleanup report. Cleanup uses its own timeout.
// The shared pause and resume timeout is much too short.
// A deletion pass needs a longer timeout.
func (c *Client) Cleanup(ctx context.Context, ep Endpoint, req CleanupRequest) (CleanupResult, error) {
	var result CleanupResult
	slow := *c.HTTP
	slow.Timeout = cleanupTimeout
	if err := postJSON(ctx, &slow, ep, "cleanup", req, &result); err != nil {
		return CleanupResult{}, err
	}
	return result, nil
}

func (c *Client) post(ctx context.Context, ep Endpoint, action, incidentID string) error {
	return postJSON(ctx, c.HTTP, ep, action, incident{IncidentID: incidentID}, nil)
}

// postJSON encodes req and posts it to action.
// It decodes a 2xx response into out. It decodes only if out is not nil.
// It reports a failed body close if no other error occurred.
func postJSON(ctx context.Context, httpClient *http.Client, ep Endpoint, action string, req any, out any) (err error) {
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

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("%s: close response body: %w", url, cerr)
		}
	}()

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

// getJSON fetches url and decodes a 2xx response into out.
// It reports a failed body close if no other error occurred.
func (c *Client) getJSON(ctx context.Context, url string, out any) (err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("%s: close response body: %w", url, cerr)
		}
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("%s returned %s", url, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s: decode response: %w", url, err)
	}
	return nil
}
