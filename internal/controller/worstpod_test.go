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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	storagev1alpha1 "github.com/Ru0k3/MAYDAY/api/v1alpha1"
	"github.com/Ru0k3/MAYDAY/internal/measure"
)

func benchPod(name string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name)},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceEphemeralStorage: resource.MustParse(testOneGi),
					},
				},
			}},
		},
	}
}

// One sample each means no velocity and no TTE for either Pod, so the
// no-TTE ordering decides: most storage, then name.
func TestWorstPodTieIsStable(t *testing.T) {
	a, b := benchPod("bench-a"), benchPod("bench-b")
	r := &StorageCheckpointPolicyReconciler{}
	now := time.Now()
	for _, uid := range []types.UID{"bench-a", "bench-b"} {
		r.samples.append(uid, measure.Sample{Time: now, Fetched: now, UsedBytes: 100})
	}

	for _, order := range [][]corev1.Pod{{a, b}, {b, a}} {
		pick, ok := r.selectWorst(&storagev1alpha1.StorageCheckpointPolicy{}, order, time.Minute)
		if !ok || pick.pod.Name != "bench-a" || pick.usedBytes != 100 {
			t.Fatalf("selectWorst(%v) = %s/%d/%t, want bench-a/100/true", order, pick.pod.Name, pick.usedBytes, ok)
		}
	}
}

func TestWorstPodHigherUsageWinsDespiteName(t *testing.T) {
	b := benchPod("bench-b")
	r := &StorageCheckpointPolicyReconciler{}
	now := time.Now()
	r.samples.append("bench-a", measure.Sample{Time: now, Fetched: now, UsedBytes: 100})
	r.samples.append("bench-b", measure.Sample{Time: now, Fetched: now, UsedBytes: 200})

	pick, ok := r.selectWorst(&storagev1alpha1.StorageCheckpointPolicy{}, []corev1.Pod{benchPod("bench-a"), b}, time.Minute)
	if !ok || pick.pod.Name != "bench-b" || pick.usedBytes != 200 {
		t.Fatalf("selectWorst = %s/%d/%t, want bench-b/200/true", pick.pod.Name, pick.usedBytes, ok)
	}
}

const testMB = 1000 * 1000

// mbPod is a Pod with a 1000MB ephemeral-storage limit.
func mbPod(name string) corev1.Pod {
	return mbPodLimit(name, "1000M")
}

func mbPodLimit(name, limit string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name)},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceEphemeralStorage: resource.MustParse(limit),
			}},
		}}},
	}
}

// addSeriesMB appends samples 10s apart ending at now, values in MB.
func addSeriesMB(r *StorageCheckpointPolicyReconciler, uid string, now time.Time, valuesMB ...int64) {
	for i, v := range valuesMB {
		at := now.Add(time.Duration(i-len(valuesMB)+1) * 10 * time.Second)
		r.samples.append(types.UID(uid), measure.Sample{Time: at, Fetched: at, UsedBytes: v * testMB})
	}
}

// The decision example: Pod A 900MB/1000MB at 1MB/s (TTE 100s), Pod B
// 700MB/1000MB at 30MB/s (TTE 10s). Percent-full picks A; TTE-first
// must pick B, the real danger.
func TestSelectWorstTTEBeatsPercent(t *testing.T) {
	r := &StorageCheckpointPolicyReconciler{}
	now := time.Now()
	addSeriesMB(r, "pod-a", now, 880, 890, 900)
	addSeriesMB(r, "pod-b", now, 100, 400, 700)

	pick, ok := r.selectWorst(&storagev1alpha1.StorageCheckpointPolicy{},
		[]corev1.Pod{mbPod("pod-a"), mbPod("pod-b")}, time.Minute)
	if !ok || pick.pod.Name != "pod-b" {
		t.Fatalf("selectWorst = %s/%t, want pod-b/true", pick.pod.Name, ok)
	}
	if pick.tte == nil || *pick.tte < 9 || *pick.tte > 11 {
		t.Fatalf("pod-b TTE = %v, want about 10s", pick.tte)
	}
}

// A flat Pod below the 95% guardrail has no TTE and ranks after every
// TTE Pod, even at 94% full.
func TestSelectWorstNoTTERanksAfterTTE(t *testing.T) {
	r := &StorageCheckpointPolicyReconciler{}
	now := time.Now()
	addSeriesMB(r, "pod-flat", now, 940, 940, 940)
	addSeriesMB(r, "pod-growing", now, 480, 490, 500)

	pick, ok := r.selectWorst(&storagev1alpha1.StorageCheckpointPolicy{},
		[]corev1.Pod{mbPod("pod-flat"), mbPod("pod-growing")}, time.Minute)
	if !ok || pick.pod.Name != "pod-growing" {
		t.Fatalf("selectWorst = %s/%t, want pod-growing/true", pick.pod.Name, ok)
	}
}

// Guardrail: a 99% full Pod with no TTE ranks with a synthetic 60s —
// ahead of a 500s countdown, behind a real 10s countdown. The synthetic
// value is ranking only; the estimate still reports no TTE.
func TestSelectWorstNearLineNoTTEGuardrail(t *testing.T) {
	now := time.Now()

	r := &StorageCheckpointPolicyReconciler{}
	addSeriesMB(r, "pod-near", now, 990, 990, 990)
	addSeriesMB(r, "pod-slow", now, 480, 490, 500) // 1MB/s, TTE 500s
	pick, ok := r.selectWorst(&storagev1alpha1.StorageCheckpointPolicy{},
		[]corev1.Pod{mbPod("pod-slow"), mbPod("pod-near")}, time.Minute)
	if !ok || pick.pod.Name != "pod-near" {
		t.Fatalf("vs 500s: selectWorst = %s/%t, want pod-near/true", pick.pod.Name, ok)
	}
	if pick.estimate.TimeToThresholdSeconds != nil {
		t.Fatalf("synthetic TTE leaked into estimate: %v", *pick.estimate.TimeToThresholdSeconds)
	}

	r = &StorageCheckpointPolicyReconciler{}
	addSeriesMB(r, "pod-near", now, 990, 990, 990)
	addSeriesMB(r, "pod-fast", now, 100, 400, 700) // 30MB/s, TTE 10s
	pick, ok = r.selectWorst(&storagev1alpha1.StorageCheckpointPolicy{},
		[]corev1.Pod{mbPod("pod-near"), mbPod("pod-fast")}, time.Minute)
	if !ok || pick.pod.Name != "pod-fast" {
		t.Fatalf("vs 10s: selectWorst = %s/%t, want pod-fast/true", pick.pod.Name, ok)
	}
}

// A Pod at the line ranks with TTE 0, ahead of a fast-growing Pod.
func TestSelectWorstAtLineIsTop(t *testing.T) {
	r := &StorageCheckpointPolicyReconciler{}
	now := time.Now()
	addSeriesMB(r, "pod-full", now, 1000, 1000, 1000)
	addSeriesMB(r, "pod-fast", now, 100, 400, 700)

	pick, ok := r.selectWorst(&storagev1alpha1.StorageCheckpointPolicy{},
		[]corev1.Pod{mbPod("pod-fast"), mbPod("pod-full")}, time.Minute)
	if !ok || pick.pod.Name != "pod-full" || pick.tte == nil || *pick.tte != 0 {
		t.Fatalf("selectWorst = %s/%v/%t, want pod-full/0/true", pick.pod.Name, pick.tte, ok)
	}
}

// Equal TTE: most storage (highest percent of limit) wins.
func TestSelectWorstEqualTTEMostStorageWins(t *testing.T) {
	r := &StorageCheckpointPolicyReconciler{}
	now := time.Now()
	// Both grow at 2MB/s with 200MB left: TTE 100s each. Pod A is 80% of
	// its 1000MB limit, Pod B 60% of its 500MB limit.
	addSeriesMB(r, "pod-a", now, 760, 780, 800)
	addSeriesMB(r, "pod-b", now, 260, 280, 300)

	pick, ok := r.selectWorst(&storagev1alpha1.StorageCheckpointPolicy{},
		[]corev1.Pod{mbPodLimit("pod-b", "500M"), mbPod("pod-a")}, time.Minute)
	if !ok || pick.pod.Name != "pod-a" {
		t.Fatalf("selectWorst = %s/%t, want pod-a/true (equal TTE, more storage)", pick.pod.Name, ok)
	}
}

// Stickiness: during an active incident the status Pod stays worst unless
// the challenger is Critical with less than half its TTE.
func TestSelectWorstStickiness(t *testing.T) {
	policy := func(phase, observed string) *storagev1alpha1.StorageCheckpointPolicy {
		p := &storagev1alpha1.StorageCheckpointPolicy{}
		p.Status.Phase = phase
		p.Status.ObservedPod = observed
		return p
	}
	now := time.Now()

	// Current pod-a TTE 100s, challenger pod-b TTE 10s and Critical:
	// 10 < 100/2, so the challenger takes over even mid-incident.
	r := &StorageCheckpointPolicyReconciler{}
	addSeriesMB(r, "pod-a", now, 880, 890, 900)
	addSeriesMB(r, "pod-b", now, 100, 400, 700)
	pick, ok := r.selectWorst(policy("Warning", "pod-a"),
		[]corev1.Pod{mbPod("pod-a"), mbPod("pod-b")}, time.Minute)
	if !ok || pick.pod.Name != "pod-b" {
		t.Fatalf("critical challenger: selectWorst = %s/%t, want pod-b/true", pick.pod.Name, ok)
	}

	// Current pod-a TTE 30s, challenger pod-b TTE 20s: both Critical, but
	// 20 is not less than half of 30, so the incident Pod stays worst.
	r = &StorageCheckpointPolicyReconciler{}
	addSeriesMB(r, "pod-a", now, 925, 940, 955) // 1.5MB/s, 45MB left, TTE 30s
	addSeriesMB(r, "pod-b", now, 600, 700, 800) // 10MB/s, 200MB left, TTE 20s
	pick, ok = r.selectWorst(policy("Critical", "pod-a"),
		[]corev1.Pod{mbPod("pod-a"), mbPod("pod-b")}, time.Minute)
	if !ok || pick.pod.Name != "pod-a" {
		t.Fatalf("near challenger: selectWorst = %s/%t, want pod-a/true (stickiness)", pick.pod.Name, ok)
	}

	// Replacement Pod reusing the incident Pod's name (pause confirmed for
	// a different UID) gets no stickiness: plain TTE order applies.
	r = &StorageCheckpointPolicyReconciler{}
	addSeriesMB(r, "pod-a", now, 880, 890, 900)
	addSeriesMB(r, "pod-b", now, 100, 400, 700)
	p := policy("Warning", "pod-a")
	p.Status.Paused = true
	p.Status.PausedPodUID = "old-uid"
	pick, ok = r.selectWorst(p, []corev1.Pod{mbPod("pod-a"), mbPod("pod-b")}, time.Minute)
	if !ok || pick.pod.Name != "pod-b" {
		t.Fatalf("replaced incident Pod: selectWorst = %s/%t, want pod-b/true", pick.pod.Name, ok)
	}

	// No active incident: plain TTE order, pod-b wins.
	pick, ok = r.selectWorst(policy("Normal", "pod-a"),
		[]corev1.Pod{mbPod("pod-a"), mbPod("pod-b")}, time.Minute)
	if !ok || pick.pod.Name != "pod-b" {
		t.Fatalf("no incident: selectWorst = %s/%t, want pod-b/true", pick.pod.Name, ok)
	}
}

func limitPod(initLimits, appLimits []string) corev1.Pod {
	limits := func(v string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse(v)}
	}
	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod"}}
	for _, v := range initLimits {
		pod.Spec.InitContainers = append(pod.Spec.InitContainers, corev1.Container{Resources: corev1.ResourceRequirements{Limits: limits(v)}})
	}
	for _, v := range appLimits {
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Resources: corev1.ResourceRequirements{Limits: limits(v)}})
	}
	return pod
}

func TestPodEphemeralLimit(t *testing.T) {
	oneGi := int64(1 << 30)
	tests := []struct {
		name string
		init []string
		app  []string
		want int64
	}{
		{"app only", nil, []string{testOneGi}, oneGi},
		{"two app containers sum", nil, []string{testOneGi, "2Gi"}, 3 * oneGi},
		{"init below app sum", []string{testOneGi}, []string{testOneGi}, oneGi},
		{"two init containers do not sum", []string{testOneGi, testOneGi}, []string{testOneGi}, oneGi},
		{"largest init wins", []string{"3Gi"}, []string{testOneGi}, 3 * oneGi},
		{"init only", []string{"2Gi"}, nil, 2 * oneGi},
		{"no limits", nil, nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := podEphemeralLimit(limitPod(tt.init, tt.app)); got != tt.want {
				t.Errorf("podEphemeralLimit = %d, want %d", got, tt.want)
			}
		})
	}
}
