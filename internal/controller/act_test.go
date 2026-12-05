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
		ObjectMeta: metav1.ObjectMeta{Name: "app"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
	}

	tests := []struct {
		name string
		from predict.Level
		to   predict.Level
		want string
	}{
		{"enters warning", predict.LevelNormal, predict.LevelWarning, "pause"},
		{"skips to critical", predict.LevelNotice, predict.LevelCritical, "pause"},
		{"already paused at critical", predict.LevelWarning, predict.LevelCritical, ""},
		{"stays paused through notice", predict.LevelWarning, predict.LevelNotice, ""},
		{"resumes at normal", predict.LevelCritical, predict.LevelNormal, "resume"},
		{"notice does not pause", predict.LevelNotice, predict.LevelNormal, ""},
		{"normal does not act", predict.LevelNormal, predict.LevelNormal, ""},
		{"recovery resumes the ramp", predict.LevelCritical, predict.LevelRecovery, "resume"},
		{"recovery re-pauses on new risk", predict.LevelRecovery, predict.LevelCritical, "pause"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := &fakeApp{}
			r := &StorageCheckpointPolicyReconciler{App: app}
			r.act(context.Background(), policy, pod, tt.from, tt.to)

			if tt.want == "" {
				if len(app.calls) != 0 {
					t.Fatalf("unexpected calls: %v", app.calls)
				}
				return
			}
			if len(app.calls) != 1 {
				t.Fatalf("got %d calls, want 1: %v", len(app.calls), app.calls)
			}
			if !strings.HasPrefix(app.calls[0], tt.want+" http://10.0.0.1:8080/mayday/") {
				t.Errorf("call = %q, want %s to the Pod endpoint", app.calls[0], tt.want)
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
			r.act(context.Background(), tt.policy, tt.pod, predict.LevelNormal, predict.LevelWarning)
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
	r.act(context.Background(), policy, corev1.Pod{Status: corev1.PodStatus{PodIP: "10.0.0.1"}}, predict.LevelNormal, predict.LevelWarning)

	if len(events.messages) != 1 || !strings.Contains(events.messages[0], "PauseFailed") {
		t.Fatalf("events = %v, want one PauseFailed", events.messages)
	}
}
