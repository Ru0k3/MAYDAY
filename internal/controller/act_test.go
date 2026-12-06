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

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	storagev1alpha1 "github.com/Ru0k3/MAYDAY/api/v1alpha1"
	"github.com/Ru0k3/MAYDAY/internal/appclient"
	"github.com/Ru0k3/MAYDAY/internal/predict"
)

type fakeApp struct {
	calls []string
	err   error
}

func (f *fakeApp) Pause(_ context.Context, ep appclient.Endpoint, id string) error {
	f.calls = append(f.calls, "pause "+ep.URL("pause")+" "+id)
	return f.err
}

func (f *fakeApp) Resume(_ context.Context, ep appclient.Endpoint, id string) error {
	f.calls = append(f.calls, "resume "+ep.URL("resume")+" "+id)
	return f.err
}

func (f *fakeApp) Checkpoint(_ context.Context, _ appclient.Endpoint, req appclient.CheckpointRequest) (appclient.CheckpointStatus, error) {
	f.calls = append(f.calls, fmt.Sprintf("checkpoint %d", req.Generation))
	return appclient.CheckpointStatus{}, f.err
}

func (f *fakeApp) CleanupCandidates(_ context.Context, _ appclient.Endpoint, gen int64) (appclient.CleanupManifest, error) {
	f.calls = append(f.calls, fmt.Sprintf("cleanupcandidates %d", gen))
	return appclient.CleanupManifest{Generation: gen}, f.err
}

func (f *fakeApp) Cleanup(_ context.Context, _ appclient.Endpoint, req appclient.CleanupRequest) (appclient.CleanupResult, error) {
	f.calls = append(f.calls, fmt.Sprintf("cleanup %d", req.Lease.Generation))
	return appclient.CleanupResult{LeaseID: req.Lease.ID}, f.err
}

func TestActOnTransitions(t *testing.T) {
	policy := &storagev1alpha1.StorageCheckpointPolicy{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID("uid-1")},
		Spec: storagev1alpha1.StorageCheckpointPolicySpec{
			AppEndpoint: storagev1alpha1.AppEndpoint{Port: 8080, BasePath: "/mayday"},
		},
	}
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", UID: types.UID("pod-uid")},
		Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
	}

	tests := []struct {
		name   string
		paused bool
		uid    string
		level  predict.Level
		want   string
	}{
		{"enters warning", false, "", predict.LevelWarning, "pause"},
		{"skips to critical", false, "", predict.LevelCritical, "pause"},
		{"already paused at critical", true, "pod-uid", predict.LevelCritical, ""},
		{"stays paused through notice", true, "pod-uid", predict.LevelNotice, ""},
		{"resumes at normal", true, "pod-uid", predict.LevelNormal, "resume"},
		{"notice does not pause", false, "", predict.LevelNormal, ""},
		{"normal does not act", false, "", predict.LevelNormal, ""},
		{"recovery resumes the ramp", true, "pod-uid", predict.LevelRecovery, "resume"},
		{"recovery re-pauses on new risk", false, "", predict.LevelCritical, "pause"},
		{"pause confirmed for another Pod is not this Pod", true, "other-uid", predict.LevelWarning, "pause"},
		{"notice for another Pod does not hold the pause", true, "other-uid", predict.LevelNotice, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := &fakeApp{}
			r := &StorageCheckpointPolicyReconciler{App: app}
			status := &storagev1alpha1.StorageCheckpointPolicyStatus{Paused: tt.paused, PausedPodUID: tt.uid}
			changed := false
			r.act(context.Background(), policy, status, pod, tt.level, &changed)

			if tt.want == "" {
				if len(app.calls) != 0 {
					t.Fatalf("unexpected calls: %v", app.calls)
				}
				if status.Paused != tt.paused || status.PausedPodUID != tt.uid {
					t.Fatalf("status changed without a call: %+v", status)
				}
				if changed {
					t.Fatal("changed must stay false without a call")
				}
				return
			}
			if len(app.calls) != 1 {
				t.Fatalf("got %d calls, want 1: %v", len(app.calls), app.calls)
			}
			if !strings.HasPrefix(app.calls[0], tt.want+" http://10.0.0.1:8080/mayday/") {
				t.Errorf("call = %q, want %s to the Pod endpoint", app.calls[0], tt.want)
			}
			if !changed {
				t.Fatal("a confirmed call must mark status changed")
			}
			if tt.want == "pause" && (!status.Paused || status.PausedPodUID != "pod-uid") {
				t.Fatalf("pause not recorded: %+v", status)
			}
			if tt.want == "resume" && (status.Paused || status.PausedPodUID != "") {
				t.Fatalf("resume not recorded: %+v", status)
			}
		})
	}
}

func TestActSkipsUnconfigured(t *testing.T) {
	policy := &storagev1alpha1.StorageCheckpointPolicy{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID("uid-1")},
		Spec: storagev1alpha1.StorageCheckpointPolicySpec{
			AppEndpoint: storagev1alpha1.AppEndpoint{Port: 8080},
		},
	}
	pod := corev1.Pod{Status: corev1.PodStatus{PodIP: "10.0.0.1"}}

	tests := []struct {
		name   string
		app    App
		policy *storagev1alpha1.StorageCheckpointPolicy
		pod    corev1.Pod
	}{
		{"no app client", nil, policy, pod},
		{"no port", &fakeApp{}, &storagev1alpha1.StorageCheckpointPolicy{
			ObjectMeta: policy.ObjectMeta,
			Spec:       storagev1alpha1.StorageCheckpointPolicySpec{},
		}, pod},
		{"no pod IP", &fakeApp{}, policy, corev1.Pod{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &StorageCheckpointPolicyReconciler{App: tt.app}
			status := &storagev1alpha1.StorageCheckpointPolicyStatus{}
			changed := false
			r.act(context.Background(), tt.policy, status, tt.pod, predict.LevelWarning, &changed)
			if changed {
				t.Fatal("a skipped call must not mark status changed")
			}
		})
	}
}

func TestActFailureEmitsEvent(t *testing.T) {
	policy := &storagev1alpha1.StorageCheckpointPolicy{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID("uid-1")},
		Spec: storagev1alpha1.StorageCheckpointPolicySpec{
			AppEndpoint: storagev1alpha1.AppEndpoint{Port: 8080},
		},
	}
	events := &stubEvents{}
	r := &StorageCheckpointPolicyReconciler{App: &fakeApp{err: errors.New("connection refused")}, Recorder: events}
	status := &storagev1alpha1.StorageCheckpointPolicyStatus{}
	changed := false
	r.act(context.Background(), policy, status, corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID("pod-uid")},
		Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
	}, predict.LevelWarning, &changed)

	if len(events.messages) != 1 || !strings.Contains(events.messages[0], "PauseFailed") {
		t.Fatalf("events = %v, want one PauseFailed", events.messages)
	}
	if status.Paused || status.PausedPodUID != "" || changed {
		t.Fatalf("failed pause must not confirm: %+v changed=%v", status, changed)
	}
}

// flakyApp fails its first pause, then succeeds: the retry path.
type flakyApp struct {
	fakeApp
	pauseAttempts int
}

func (f *flakyApp) Pause(ctx context.Context, ep appclient.Endpoint, id string) error {
	f.pauseAttempts++
	if f.pauseAttempts == 1 {
		f.calls = append(f.calls, "pause "+ep.URL("pause")+" "+id)
		return errors.New("connection refused")
	}
	return f.fakeApp.Pause(ctx, ep, id)
}

func TestActRetriesFailedPause(t *testing.T) {
	policy := &storagev1alpha1.StorageCheckpointPolicy{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID("uid-1")},
		Spec: storagev1alpha1.StorageCheckpointPolicySpec{
			AppEndpoint: storagev1alpha1.AppEndpoint{Port: 8080, BasePath: "/mayday"},
		},
	}
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", UID: types.UID("pod-uid")},
		Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
	}
	events := &stubEvents{}
	app := &flakyApp{}
	r := &StorageCheckpointPolicyReconciler{App: app, Recorder: events}
	status := &storagev1alpha1.StorageCheckpointPolicyStatus{}

	// First tick: the pause fails, nothing is confirmed, PauseFailed fires.
	changed := false
	r.act(context.Background(), policy, status, pod, predict.LevelWarning, &changed)
	if status.Paused || status.PausedPodUID != "" || changed {
		t.Fatalf("failed pause must not confirm: %+v changed=%v", status, changed)
	}

	// Second tick, same level: the retry succeeds and confirms the pause.
	changed = false
	r.act(context.Background(), policy, status, pod, predict.LevelWarning, &changed)
	if !status.Paused || status.PausedPodUID != "pod-uid" || !changed {
		t.Fatalf("retry must confirm the pause: %+v changed=%v", status, changed)
	}
	if len(app.calls) != 2 {
		t.Fatalf("pause calls = %d, want 2 (failed attempt plus retry)", len(app.calls))
	}
	if len(events.messages) != 2 ||
		!strings.Contains(events.messages[0], "PauseFailed") ||
		!strings.Contains(events.messages[1], "Paused") {
		t.Fatalf("events = %v, want PauseFailed then Paused", events.messages)
	}

	// Third tick: confirmed, so no further call.
	r.act(context.Background(), policy, status, pod, predict.LevelWarning, &changed)
	if len(app.calls) != 2 {
		t.Fatalf("pause calls = %d after confirmation, want 2", len(app.calls))
	}
}
