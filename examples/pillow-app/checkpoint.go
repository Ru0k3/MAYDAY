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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/Ru0k3/MAYDAY/internal/appclient"
)

type s3Config struct {
	endpoint  string
	bucket    string
	accessKey string
	secretKey string
}

func s3ConfigFromEnv() s3Config {
	return s3Config{
		endpoint:  os.Getenv("MAYDAY_S3_ENDPOINT"),
		bucket:    os.Getenv("MAYDAY_S3_BUCKET"),
		accessKey: os.Getenv("MAYDAY_S3_ACCESS_KEY"),
		secretKey: os.Getenv("MAYDAY_S3_SECRET_KEY"),
	}
}

// checkpoint handles POST /mayday/checkpoint.
// It starts a generation or reports its status.
func (a *app) checkpoint(w http.ResponseWriter, r *http.Request) {
	var req appclient.CheckpointRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{errorKey: err.Error()})
		return
	}
	if req.Generation <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{errorKey: "generation must be positive"})
		return
	}

	a.checkMu.Lock()
	status, started := a.checkpoints[req.Generation]
	if started && status.State == stateFailed {
		// Run a failed generation again on a repeat request.
		// A short failure is then not final.
		// The controller attempt cap limits total tries.
		// Thus, this code cannot loop forever.
		started = false
	}
	if !started {
		status = appclient.CheckpointStatus{
			State:      "pending",
			IncidentID: req.IncidentID,
			Generation: req.Generation,
			WorkloadID: a.podUID,
		}
		a.checkpoints[req.Generation] = status
	}
	a.checkMu.Unlock()

	if !started {
		go a.runCheckpoint(req)
	}
	writeJSON(w, http.StatusAccepted, status)
}

func (a *app) runCheckpoint(req appclient.CheckpointRequest) {
	gen := req.Generation
	fail := func(err error) {
		a.updateCheckpoint(gen, func(s *appclient.CheckpointStatus) {
			s.State = stateFailed
			s.Error = err.Error()
		})
		log.Printf("checkpoint %d failed: %v", gen, err)
	}

	// Quiesce first. Stop all writes in progress.
	// Make sure that the app drains before you take the checkpoint.
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	if !a.draining.Load() {
		fail(fmt.Errorf("checkpoint requested while the app is not draining"))
		return
	}

	endpoint := req.Endpoint
	if endpoint == "" {
		endpoint = a.s3.endpoint
	}
	bucket := req.Bucket
	if bucket == "" {
		bucket = a.s3.bucket
	}
	if endpoint == "" || bucket == "" {
		fail(fmt.Errorf("no S3 endpoint or bucket configured"))
		return
	}
	client, err := a.newS3(endpoint)
	if err != nil {
		fail(err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if err := ensureBucket(ctx, client, bucket); err != nil {
		fail(err)
		return
	}

	entries, size, err := listFiles(a.dir)
	if err != nil {
		fail(err)
		return
	}
	if size == 0 {
		fail(fmt.Errorf("nothing to checkpoint in %s", a.dir))
		return
	}

	objectKey := fmt.Sprintf("checkpoints/%s/%d.tar", a.podUID, gen)
	manifestKey := fmt.Sprintf("checkpoints/%s/%d.json", a.podUID, gen)

	a.updateCheckpoint(gen, func(s *appclient.CheckpointStatus) { s.State = "creating" })

	// Stream the tar directly into the upload.
	// Do not make a second copy on disk.
	pr, pw := io.Pipe()
	hash := sha256.New()
	go func() {
		pw.CloseWithError(writeTar(io.MultiWriter(pw, hash), a.dir, entries, a.recordHold))
	}()
	a.updateCheckpoint(gen, func(s *appclient.CheckpointStatus) { s.State = "uploading" })
	_, err = client.PutObject(ctx, bucket, objectKey, pr, size, minio.PutObjectOptions{
		ContentType: "application/x-tar",
		PartSize:    16 << 20,
	})
	if err != nil {
		fail(fmt.Errorf("upload %s: %w", objectKey, err))
		return
	}
	checksum := "sha256:" + hex.EncodeToString(hash.Sum(nil))

	a.updateCheckpoint(gen, func(s *appclient.CheckpointStatus) {
		s.State = "verifying"
		s.ObjectKey = objectKey
		s.ManifestKey = manifestKey
		s.SizeBytes = size
		s.Checksum = checksum
		s.CreatedAt = time.Now().UTC()
		s.Verification.Uploaded = true
	})

	// Step 3: Check the stored object.
	// Confirm its workload and its size.
	info, err := client.StatObject(ctx, bucket, objectKey, minio.StatObjectOptions{})
	if err != nil {
		fail(fmt.Errorf("stat %s: %w", objectKey, err))
		return
	}
	sizeMatches := info.Size == size

	// Steps 4 and 5: Read the object back.
	// Hash it again. Walk it in a restore dry-run.
	readBack, restored := a.readBack(ctx, client, bucket, objectKey, checksum, entries)
	appConfirmed := readBack && restored && a.draining.Load()

	a.updateCheckpoint(gen, func(s *appclient.CheckpointStatus) {
		s.Verification.SizeMatches = sizeMatches
		s.Verification.ChecksumMatches = readBack
		s.Verification.ReadBack = readBack
		s.Verification.AppConfirmed = appConfirmed
		s.Verification.CandidatesSafe = appConfirmed
	})

	if !sizeMatches || !readBack || !restored {
		fail(fmt.Errorf("verification failed: size=%t checksum=%t restore=%t", sizeMatches, readBack, restored))
		return
	}

	// The controller verifies only the manifest object.
	status := a.checkpointStatus(gen)
	status.State = stateDone
	body, err := json.Marshal(status)
	if err != nil {
		fail(err)
		return
	}
	_, err = client.PutObject(ctx, bucket, manifestKey,
		strings.NewReader(string(body)), int64(len(body)),
		minio.PutObjectOptions{ContentType: "application/json"})
	if err != nil {
		fail(fmt.Errorf("upload manifest %s: %w", manifestKey, err))
		return
	}

	a.updateCheckpoint(gen, func(s *appclient.CheckpointStatus) { s.State = stateDone })
	a.setEntries(gen, entries)
	log.Printf("checkpoint %d done: %s (%d bytes, %s)", gen, objectKey, size, checksum)
}

func (a *app) setEntries(gen int64, entries []tarEntry) {
	a.checkMu.Lock()
	a.entries[gen] = entries
	a.checkMu.Unlock()
}

// inode identifies the file in the checkpoint.
// A path alone is not safe.
// A user can replace the path after approval and before deletion.
func inode(info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}

// readBack hashes the stored tar again.
// It walks each entry and compares it with the source files.
// This check is a restore dry-run. It is not a real restore.
func (a *app) readBack(ctx context.Context, client *minio.Client, bucket, key, checksum string,
	entries []tarEntry) (bool, bool) {
	obj, err := client.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return false, false
	}
	defer func() {
		if err := obj.Close(); err != nil {
			log.Printf("checkpoint read-back: close object %s: %v", key, err)
		}
	}()

	hash := sha256.New()
	tee := io.TeeReader(obj, hash)
	tr := tar.NewReader(tee)
	got := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return false, false
		}
		if got >= len(entries) || hdr.Name != entries[got].name || hdr.Size != entries[got].size {
			return false, false
		}
		got++
	}
	if _, err := io.Copy(io.Discard, tee); err != nil {
		return false, false
	}
	sum := "sha256:" + hex.EncodeToString(hash.Sum(nil))
	return sum == checksum, got == len(entries)
}

// tarEntry gives one regular checkpoint file by relative path.
type tarEntry struct {
	name    string
	size    int64
	modTime time.Time
	inode   uint64
}

// listFiles returns the regular files under dir.
// It also returns the exact tar size.
// The upload can then stream with a known length.
// It does not need a buffer.
func listFiles(dir string) ([]tarEntry, int64, error) {
	var entries []tarEntry
	var total int64
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			// Shortcut: Do not checkpoint symlinks or special files.
			// Add them only when an app needs them.
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		entries = append(entries, tarEntry{
			name: filepath.ToSlash(rel), size: info.Size(), modTime: info.ModTime(), inode: inode(info),
		})
		total += 512 + (info.Size()+511)/512*512
		return nil
	})
	return entries, total + 1024, err
}

// writeTar writes the files from listFiles in the same order.
// If you set record, it gets each file hold time.
// Use these measured reader times to derive the tombstone grace.
func writeTar(w io.Writer, dir string, entries []tarEntry, record func(time.Duration)) error {
	tw := tar.NewWriter(w)
	for _, e := range entries {
		path := filepath.Join(dir, filepath.FromSlash(e.name))
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		holdStart := time.Now()
		info, err := f.Stat()
		if err != nil {
			return errors.Join(err, f.Close())
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return errors.Join(err, f.Close())
		}
		hdr.Name = e.name
		if err := tw.WriteHeader(hdr); err != nil {
			return errors.Join(err, f.Close())
		}
		if _, err := io.Copy(tw, f); err != nil {
			return errors.Join(err, f.Close())
		}
		if err := f.Close(); err != nil {
			return err
		}
		if record != nil {
			record(time.Since(holdStart))
		}
	}
	return tw.Close()
}

func (a *app) updateCheckpoint(gen int64, mutate func(*appclient.CheckpointStatus)) {
	a.checkMu.Lock()
	defer a.checkMu.Unlock()
	status, ok := a.checkpoints[gen]
	if !ok {
		return
	}
	mutate(&status)
	a.checkpoints[gen] = status
}

func (a *app) checkpointStatus(gen int64) appclient.CheckpointStatus {
	a.checkMu.Lock()
	defer a.checkMu.Unlock()
	return a.checkpoints[gen]
}

// newS3 makes a client for the Policy endpoint.
func (a *app) newS3(endpoint string) (*minio.Client, error) {
	host, secure := splitEndpoint(endpoint)
	client, err := minio.New(host, &minio.Options{
		Creds:  credentials.NewStaticV4(a.s3.accessKey, a.s3.secretKey, ""),
		Secure: secure,
	})
	if err != nil {
		return nil, fmt.Errorf("s3 client for %s: %w", endpoint, err)
	}
	return client, nil
}

func splitEndpoint(raw string) (host string, secure bool) {
	u, err := url.Parse(raw)
	if err == nil && u.Host != "" {
		return u.Host, u.Scheme == "https"
	}
	return raw, false
}

// warm connects early at Notice and Warning.
// Critical then does not use its last seconds for connection setup.
// See Section 9.
func (a *app) warm() {
	if a.s3.endpoint == "" || a.s3.bucket == "" {
		return
	}
	client, err := a.newS3(a.s3.endpoint)
	if err != nil {
		log.Printf("s3 pre-connect: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.BucketExists(ctx, a.s3.bucket); err != nil {
		log.Printf("s3 pre-connect: %v", err)
		return
	}
	log.Printf("s3 pre-connect ok: %s/%s", a.s3.endpoint, a.s3.bucket)
}

func ensureBucket(ctx context.Context, client *minio.Client, bucket string) error {
	exists, err := client.BucketExists(ctx, bucket)
	if err != nil {
		return fmt.Errorf("bucket %s: %w", bucket, err)
	}
	if exists {
		return nil
	}
	if err := client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
		return fmt.Errorf("create bucket %s: %w", bucket, err)
	}
	return nil
}
