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

func TestWorstPodTieIsStable(t *testing.T) {
	a, b := benchPod("bench-a"), benchPod("bench-b")
	r := &StorageCheckpointPolicyReconciler{}
	now := time.Now()
	for _, uid := range []types.UID{"bench-a", "bench-b"} {
		r.samples.append(uid, measure.Sample{Fetched: now, UsedBytes: 100})
	}

	for _, order := range [][]corev1.Pod{{a, b}, {b, a}} {
		worst, used, ok := r.worstPod(order, time.Minute)
		if !ok || worst.Name != "bench-a" || used != 100 {
			t.Fatalf("worstPod(%v) = %s/%d/%t, want bench-a/100/true", order, worst.Name, used, ok)
		}
	}
}

func TestWorstPodHigherUsageWinsDespiteName(t *testing.T) {
	b := benchPod("bench-b")
	r := &StorageCheckpointPolicyReconciler{}
	now := time.Now()
	r.samples.append("bench-a", measure.Sample{Fetched: now, UsedBytes: 100})
	r.samples.append("bench-b", measure.Sample{Fetched: now, UsedBytes: 200})

	worst, used, ok := r.worstPod([]corev1.Pod{benchPod("bench-a"), b}, time.Minute)
	if !ok || worst.Name != "bench-b" || used != 200 {
		t.Fatalf("worstPod = %s/%d/%t, want bench-b/200/true", worst.Name, used, ok)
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
