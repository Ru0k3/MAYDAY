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
						corev1.ResourceEphemeralStorage: resource.MustParse("1Gi"),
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
