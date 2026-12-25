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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	storagev1alpha1 "github.com/Ru0k3/MAYDAY/api/v1alpha1"
)

// The field-index tests share these selector fixtures.
const (
	testLabelTier = "tier"
	testTierAPI   = "api"
	testAppWeb    = "web"
	testAppOther  = "other"
)

func policiesForPodClient(t *testing.T, withIndex bool, policies ...*storagev1alpha1.StorageCheckpointPolicy) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	if err := storagev1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	objs := make([]client.Object, 0, len(policies))
	for _, p := range policies {
		objs = append(objs, p)
	}
	b := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...)
	if withIndex {
		b.WithIndex(&storagev1alpha1.StorageCheckpointPolicy{}, policySelectorIndex, policySelectorIndexKeys)
	}
	return b.Build()
}

func testPolicy(name, namespace string, selector metav1.LabelSelector) *storagev1alpha1.StorageCheckpointPolicy {
	return &storagev1alpha1.StorageCheckpointPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       storagev1alpha1.StorageCheckpointPolicySpec{Selector: selector},
	}
}

// TestPoliciesForPodFindsOnlySelectorsThatMatch pins the field-index mapping.
// A Pod event enqueues each Policy with a matching selector.
// It enqueues no other Policy.
// A Policy can share two labels with the Pod.
// The event still enqueues that Policy once.
// The lookup finds a matchExpressions-only Policy through the expressions bucket.
// The event must never enqueue Policies from another namespace.
func TestPoliciesForPodFindsOnlySelectorsThatMatch(t *testing.T) {
	ns := testNamespace
	policies := []*storagev1alpha1.StorageCheckpointPolicy{
		testPolicy("web", ns, metav1.LabelSelector{MatchLabels: map[string]string{testAppName: testAppWeb}}),
		testPolicy("web-api", ns, metav1.LabelSelector{MatchLabels: map[string]string{testAppName: testAppWeb, testLabelTier: testTierAPI}}),
		testPolicy("other", ns, metav1.LabelSelector{MatchLabels: map[string]string{testAppName: testAppOther}}),
		testPolicy("not-in", ns, metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: testLabelTier, Operator: metav1.LabelSelectorOpNotIn, Values: []string{testTierAPI}},
		}}),
		testPolicy("empty", ns, metav1.LabelSelector{}),
		testPolicy("bad", ns, metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: testLabelTier, Operator: "Bogus", Values: []string{testTierAPI}},
		}}),
		testPolicy("web-elsewhere", "other-ns", metav1.LabelSelector{MatchLabels: map[string]string{testAppName: testAppWeb}}),
	}
	r := &StorageCheckpointPolicyReconciler{Client: policiesForPodClient(t, true, policies...)}

	cases := []struct {
		name   string
		labels map[string]string
		want   []string
	}{
		{"two labels match two policies, once each", map[string]string{testAppName: testAppWeb, testLabelTier: testTierAPI}, []string{testAppWeb, "web-api"}},
		{"other app matches only other, not-in matches a missing tier", map[string]string{testAppName: testAppOther}, []string{"not-in", "other"}},
		{"no labels matches only not-in", nil, []string{"not-in"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: ns, Labels: tc.labels}}
			got := r.policiesForPod(context.Background(), pod)
			if len(got) != len(tc.want) {
				t.Fatalf("requests = %v, want %v", got, tc.want)
			}
			seen := map[string]bool{}
			for _, req := range got {
				if req.Namespace != ns {
					t.Fatalf("request %v is outside the Pod namespace", req)
				}
				seen[req.Name] = true
			}
			for _, w := range tc.want {
				if !seen[w] {
					t.Fatalf("requests = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// TestPoliciesForPodWithoutIndexEnqueuesNothing checks a missing field index.
// Without registration, the index lookups fail.
// The function enqueues no request for the Pod event.
// The next poll picks up the Pod instead.
// This path must not panic.
func TestPoliciesForPodWithoutIndexEnqueuesNothing(t *testing.T) {
	policies := []*storagev1alpha1.StorageCheckpointPolicy{
		testPolicy("web", testNamespace, metav1.LabelSelector{MatchLabels: map[string]string{testAppName: testAppWeb}}),
	}
	r := &StorageCheckpointPolicyReconciler{Client: policiesForPodClient(t, false, policies...)}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: testNamespace, Labels: map[string]string{testAppName: testAppWeb}}}
	if got := r.policiesForPod(context.Background(), pod); len(got) != 0 {
		t.Fatalf("requests = %v, want none without the index", got)
	}
}

// TestPolicySelectorIndexKeys pins the index buckets.
// Each matchLabels entry gives one "key=value" key.
// With no matchLabels, the function gives the expressions-only key.
// An empty selector gives no keys.
func TestPolicySelectorIndexKeys(t *testing.T) {
	policy := testPolicy("p", testNamespace, metav1.LabelSelector{
		MatchLabels: map[string]string{testAppName: testAppWeb, testLabelTier: testTierAPI},
	})
	keys := policySelectorIndexKeys(policy)
	if len(keys) != 2 {
		t.Fatalf("keys = %v, want the two matchLabels entries", keys)
	}

	expr := testPolicy("p", testNamespace, metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: testLabelTier, Operator: metav1.LabelSelectorOpNotIn, Values: []string{testTierAPI}},
	}})
	keys = policySelectorIndexKeys(expr)
	if len(keys) != 1 || keys[0] != policySelectorExpressionsOnly {
		t.Fatalf("keys = %v, want only the expressions-only key", keys)
	}

	empty := testPolicy("p", testNamespace, metav1.LabelSelector{})
	if keys := policySelectorIndexKeys(empty); len(keys) != 0 {
		t.Fatalf("keys = %v, want none for an empty selector", keys)
	}

	if keys := policySelectorIndexKeys(&corev1.Pod{}); len(keys) != 0 {
		t.Fatalf("keys = %v, want none for a non-Policy object", keys)
	}
}
