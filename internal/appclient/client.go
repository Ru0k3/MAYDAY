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
	"path/filepath"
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

// pauseResumeTimeout bounds one pause or resume call. A healthy pause is a
// flag flip measured under 1ms live, so 2s is generous for a slow but
// healthy app, while a hanging app fails fast enough for the controller's
// short retry to stay inside the decision margin. Checkpoint and cleanup
// keep their own longer bounds.
const pauseResumeTimeout = 2 * time.Second

// Pause flips the app's draining flag. The call is idempotent; incidentID lets
// the app deduplicate a retried request.
func (c *Client) Pause(ctx context.Context, ep Endpoint, incidentID string) error {
	ctx, cancel := context.WithTimeout(ctx, pauseResumeTimeout)
	defer cancel()
	return c.post(ctx, ep, "pause", incidentID)
}

// Resume clears the draining flag and lets the app start its own ramp.
func (c *Client) Resume(ctx context.Context, ep Endpoint, incidentID string) error {
	ctx, cancel := context.WithTimeout(ctx, pauseResumeTimeout)
	defer cancel()
	return c.post(ctx, ep, "resume", incidentID)
}

// CleanupCandidate is one item the application offers for deletion (Section
// 10.2). An old or large file is never a candidate on its own.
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

// CleanupManifest is the app's candidate list for a checkpoint generation.
type CleanupManifest struct {
	Generation int64 `json:"generation"`
	// BaseDir is the absolute directory the candidate paths are relative
	// to, so the controller can check root membership before approving.
	// Empty when the app does not report it; then the controller cannot
	// check and the app-side enforcement is the only bound, as before.
	BaseDir    string             `json:"baseDir,omitempty"`
	Candidates []CleanupCandidate `json:"candidates"`
}

// CandidateUnderRoots reports whether the app-relative candidate path
// resolves inside one of the Policy's cleanup roots. An empty root list
// means the Policy sets no bound, so everything is allowed. The base
// directory must be absolute: a relative one resolves against nothing and
// never matches an absolute root, so callers check that first.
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

// CleanupLease freezes the candidate set while cleanup runs. If it expires,
// deletion aborts (Section 10.3).
type CleanupLease struct {
	ID         string    `json:"id"`
	ExpiresAt  time.Time `json:"expiresAt"`
	Generation int64     `json:"generation"`
}

// CleanupRequest asks the app to execute cleanup under a lease.
type CleanupRequest struct {
	IncidentID string             `json:"incidentId"`
	Lease      CleanupLease       `json:"lease"`
	Candidates []CleanupCandidate `json:"candidates"`
	// Roots are the Policy's cleanup roots, for the app to enforce. The
	// controller also checks membership itself when the manifest reports
	// a base directory (CleanupManifest.BaseDir). An app that reports no
	// base directory is bounded by its own enforcement only, and an app
	// that lies about both can only be bounded by a sidecar
	// (docs/BUILD-NOTES.md, step 7).
	Roots []string `json:"roots,omitempty"`
}

// CleanupResult is the four-number reclamation report (Section 10.6).
type CleanupResult struct {
	LeaseID        string `json:"leaseId"`
	CandidateBytes int64  `json:"candidateBytes"`
	UnlinkedBytes  int64  `json:"unlinkedBytes"`
	HeldOpenBytes  int64  `json:"heldOpenBytes"`
	ReclaimedBytes int64  `json:"reclaimedBytes"`
}

// Checkpoint begins a generation, or reports its status if it already began.
func (c *Client) Checkpoint(ctx context.Context, ep Endpoint, req CheckpointRequest) (CheckpointStatus, error) {
	var status CheckpointStatus
	if err := postJSON(ctx, c.HTTP, ep, "checkpoint", req, &status); err != nil {
		return CheckpointStatus{}, err
	}
	return status, nil
}

// CleanupCandidates fetches the app's candidate manifest for a generation.
func (c *Client) CleanupCandidates(ctx context.Context, ep Endpoint, generation int64) (CleanupManifest, error) {
	var manifest CleanupManifest
	url := fmt.Sprintf("%s?generation=%d", ep.URL("cleanupcandidates"), generation)
	if err := c.getJSON(ctx, url, &manifest); err != nil {
		return CleanupManifest{}, err
	}
	return manifest, nil
}

// cleanupTimeout must exceed the tombstone grace plus the delete pass. The
// controller's lease is two minutes, so a timed-out cleanup is replayed, not
// repeated.
const cleanupTimeout = 90 * time.Second

// Cleanup asks the app to execute cleanup under a lease and returns the report.
// It gets its own timeout: the shared pause/resume timeout is far too short for
// a deletion pass.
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

// postJSON encodes req, posts it to action, and decodes a 2xx response into out
// when out is non-nil. A failed close is reported when nothing else failed.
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

// getJSON fetches url and decodes a 2xx response. A failed close is reported
// when nothing else failed.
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
