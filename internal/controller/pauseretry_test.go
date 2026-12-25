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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storagev1alpha1 "github.com/Ru0k3/MAYDAY/api/v1alpha1"
)

// A failed pause or resume must retry within seconds.
// It must not wait for a whole poll interval.
// Warning starts with about 47s of TTE on a 1GiB Pod.
// Saving needs about 37s.
// An 11s retry delay uses the whole decision margin.
func TestPauseResumeFailureRequeuesFast(t *testing.T) {
	tests := []struct {
		name        string
		usedBytes   int64
		paused      bool
		appErr      error
		wantRequeue time.Duration
	}{
		// At the limit, the Pod is Critical.
		// act() therefore tries to pause it.
		{name: "pause failure retries fast", usedBytes: 1000, appErr: errors.New("refused"), wantRequeue: 2 * time.Second},
		{name: "pause success keeps poll interval", usedBytes: 1000, wantRequeue: 11 * time.Second},
		// The stored Paused flag is true.
		// The level is Normal again.
		// act() therefore tries to resume the Pod.
		{name: "resume failure retries fast", usedBytes: 100, paused: true, appErr: errors.New("refused"), wantRequeue: 2 * time.Second},
		{name: "resume success keeps poll interval", usedBytes: 100, paused: true, wantRequeue: 11 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := storagev1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			policy := &storagev1alpha1.StorageCheckpointPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "test-policy", Namespace: testNamespace, UID: types.UID("uid-1")},
				Spec: storagev1alpha1.StorageCheckpointPolicySpec{
					Selector:     metav1.LabelSelector{MatchLabels: map[string]string{testAppName: testAppLabel}},
					PollInterval: "11s",
					AppEndpoint:  storagev1alpha1.AppEndpoint{Port: 8080},
				},
				Status: storagev1alpha1.StorageCheckpointPolicyStatus{
					Phase:        "Normal",
					Paused:       tc.paused,
					PausedPodUID: map[bool]string{true: testPodUID}[tc.paused],
				},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "app-0", Namespace: testNamespace, UID: types.UID(testPodUID),
					Labels: map[string]string{testAppName: testAppLabel},
				},
				Spec: corev1.PodSpec{
					NodeName: "node-a",
					Containers: []corev1.Container{{
						Name:  testAppName,
						Image: "example/app:test",
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								corev1.ResourceEphemeralStorage: resource.MustParse("1000"),
							},
						},
					}},
				},
				Status: corev1.PodStatus{PodIP: testPodIP},
			}
			r := &StorageCheckpointPolicyReconciler{
				Client: fake.NewClientBuilder().WithScheme(scheme).
					WithObjects(policy, pod).
					WithStatusSubresource(&storagev1alpha1.StorageCheckpointPolicy{}).
					Build(),
				Scheme:   scheme,
				Recorder: &stubEvents{},
				Usage: stubUsage{
					types.UID(testPodUID): {UID: types.UID(testPodUID), Time: time.Now(), UsedBytes: tc.usedBytes, Measured: true},
				},
				App: &fakeApp{err: tc.appErr},
			}
			result, err := r.Reconcile(context.Background(), reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "test-policy", Namespace: testNamespace},
			})
			if err != nil {
				t.Fatal(err)
			}
			if result.RequeueAfter != tc.wantRequeue {
				t.Errorf("RequeueAfter = %s, want %s", result.RequeueAfter, tc.wantRequeue)
			}
		})
	}
}
