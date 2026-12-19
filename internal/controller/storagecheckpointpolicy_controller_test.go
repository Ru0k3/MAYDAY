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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storagev1alpha1 "github.com/Ru0k3/MAYDAY/api/v1alpha1"
	"github.com/Ru0k3/MAYDAY/internal/measure"
)

// stubUsage stands in for the kubelet in envtest, where no kubelet exists.
type stubUsage map[types.UID]measure.PodUsage

func (s stubUsage) PodUsage(context.Context, string) (map[types.UID]measure.PodUsage, error) {
	return s, nil
}

// failingUsage stands in for a dead kubelet: every read fails.
type failingUsage struct{ err error }

func (f failingUsage) PodUsage(context.Context, string) (map[types.UID]measure.PodUsage, error) {
	return nil, f.err
}

// stubEvents records emitted events so tests can assert on them.
type stubEvents struct {
	messages []string
}

func (s *stubEvents) Eventf(_ runtime.Object, _ runtime.Object, eventType, reason, action, note string, args ...any) {
	s.messages = append(s.messages, fmt.Sprintf("%s %s: %s", eventType, reason, fmt.Sprintf(note, args...)))
}

var _ = Describe("StorageCheckpointPolicy Controller", func() {
	const (
		policyName = "test-policy"
		namespace  = testNamespace
	)

	ctx := context.Background()
	key := types.NamespacedName{Name: policyName, Namespace: namespace}

	var (
		policy  *storagev1alpha1.StorageCheckpointPolicy
		smaller *corev1.Pod
		larger  *corev1.Pod
	)

	newPod := func(name string, limit string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				Labels:    map[string]string{testAppName: testAppLabel},
			},
			Spec: corev1.PodSpec{
				NodeName: "node-a",
				Containers: []corev1.Container{{
					Name:  testAppName,
					Image: "example/app:test",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceEphemeralStorage: resource.MustParse(limit),
						},
					},
				}},
			},
		}
	}

	BeforeEach(func() {
		policy = &storagev1alpha1.StorageCheckpointPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: namespace},
			Spec: storagev1alpha1.StorageCheckpointPolicySpec{
				Selector: metav1.LabelSelector{MatchLabels: map[string]string{testAppName: testAppLabel}},
				Storage: storagev1alpha1.StorageRef{
					Bucket: "mayday-checkpoints", Endpoint: "http://rgw", CredentialsSecret: "creds",
				},
				AppEndpoint: storagev1alpha1.AppEndpoint{Port: 8080},
			},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())

		// 900 of 1000 bytes is 90%; 5000 of 100000 is 5%.
		smaller = newPod("smaller", "1000")
		larger = newPod("larger", "100000")
		Expect(k8sClient.Create(ctx, smaller)).To(Succeed())
		Expect(k8sClient.Create(ctx, larger)).To(Succeed())
	})

	AfterEach(func() {
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, policy))).To(Succeed())
		for _, pod := range []*corev1.Pod{smaller, larger} {
			// Grace 0: envtest has no kubelet, so a terminating Pod would linger
			// and collide with the next spec's create.
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: pod.Name}, &corev1.Pod{})
				return apierrors.IsNotFound(err)
			}).Should(BeTrue())
		}
	})

	It("publishes the Pod closest to its limit, not the largest Pod", func() {
		reconciler := &StorageCheckpointPolicyReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: &stubEvents{},
			Usage: stubUsage{
				smaller.UID: {UID: smaller.UID, Time: time.Now(), UsedBytes: 900, Measured: true},
				larger.UID:  {UID: larger.UID, Time: time.Now(), UsedBytes: 5000, Measured: true},
			},
		}

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		updated := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
		Expect(updated.Status.ObservedPod).To(Equal("smaller"))
		Expect(updated.Status.ObservedUsageBytes).To(Equal(int64(900)))
		Expect(updated.Status.EstimateQuality).To(Equal(estimateInsufficient))
	})

	It("does not write status when nothing changed", func() {
		reconciler := &StorageCheckpointPolicyReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: &stubEvents{},
			Usage: stubUsage{
				smaller.UID: {UID: smaller.UID, Time: time.Now(), UsedBytes: 900, Measured: true},
			},
		}

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		first := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, key, first)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		second := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, key, second)).To(Succeed())
		Expect(second.ResourceVersion).To(Equal(first.ResourceVersion))
	})

	// The v1 dead-reckoning patch wrote status on every estimate change, and
	// the projected TTE moves with the wall clock on every reconcile, so a
	// status write triggered a watch event that reconciled again and wrote
	// again (59 writes in one second on the laptop cluster). These specs pin
	// the v2 gate: a write happens only on a new sample, a level change, or
	// a worst-Pod change. Usage is nil here, so no sampling happens; the
	// samples are seeded directly, and only the seeded Pod has any, so it is
	// the worst Pod. The seeded pair gives a set, ticking TTE.
	It("does not rewrite status when the projected TTE ticks with no new sample", func() {
		// The velocity must be high enough that the projection actually
		// moves between two back-to-back reconciles: at 10 B/s the
		// projection moves 0.05 bytes in 5ms, which truncates away in the
		// int64 projected value and the TTE looks frozen. At 10 MiB/s a
		// few ms move it by tens of kilobytes, so v1 writes and v2 must
		// not. That needs a Pod with a 1Gi limit, not the 100000-byte
		// `larger` Pod from BeforeEach.
		//
		// The seed times are truncated to seconds, as the real sensor
		// is: the kubelet timestamp is a metav1.Time, second precision,
		// so a status round trip preserves it exactly. Nanosecond seed
		// times would make the refetched MeasurementTime differ from the
		// sample on every reconcile and fake a new sample.
		big := newPod("big", "1Gi")
		Expect(k8sClient.Create(ctx, big)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, big, client.GracePeriodSeconds(0)))).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: big.Name}, &corev1.Pod{})
				return apierrors.IsNotFound(err)
			}).Should(BeTrue())
		})

		now := time.Now().Truncate(time.Second)
		reconciler := &StorageCheckpointPolicyReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: &stubEvents{},
		}
		reconciler.samples.append(big.UID, measure.Sample{
			Time: now.Add(-20 * time.Second), Fetched: now.Add(-20 * time.Second), UsedBytes: 800 << 20,
		})
		reconciler.samples.append(big.UID, measure.Sample{
			Time: now.Add(-10 * time.Second), Fetched: now.Add(-10 * time.Second), UsedBytes: 900 << 20,
		})

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		first := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, key, first)).To(Succeed())
		Expect(first.Status.TimeToEvictionSeconds).NotTo(BeNil())

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		second := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, key, second)).To(Succeed())
		Expect(second.ResourceVersion).To(Equal(first.ResourceVersion))
		// The published TTE is a snapshot from the last sample, not a live
		// clock: it must not have ticked between the two reconciles.
		Expect(*second.Status.TimeToEvictionSeconds).To(Equal(*first.Status.TimeToEvictionSeconds))
	})

	It("writes status when a new sample arrives", func() {
		// Second-aligned seed times, as the real sensor is (see the
		// spec above): otherwise the refetched MeasurementTime differs
		// from the sample and fakes a new sample on every reconcile.
		now := time.Now().Truncate(time.Second)
		reconciler := &StorageCheckpointPolicyReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: &stubEvents{},
		}
		reconciler.samples.append(larger.UID, measure.Sample{
			Time: now.Add(-20 * time.Second), Fetched: now.Add(-20 * time.Second), UsedBytes: 800,
		})
		reconciler.samples.append(larger.UID, measure.Sample{
			Time: now.Add(-10 * time.Second), Fetched: now.Add(-10 * time.Second), UsedBytes: 900,
		})

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		first := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, key, first)).To(Succeed())

		reconciler.samples.append(larger.UID, measure.Sample{
			Time: now, Fetched: now, UsedBytes: 1000,
		})

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		second := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, key, second)).To(Succeed())
		Expect(second.ResourceVersion).NotTo(Equal(first.ResourceVersion))
		Expect(second.Status.ObservedUsageBytes).To(Equal(int64(1000)))
	})

	It("writes status when the level changes with no new sample", func() {
		// Second-aligned seed times, as the real sensor is (see the
		// first spec): otherwise the refetched MeasurementTime differs
		// from the sample and the write would be faked by the precision
		// artifact, not by the level change this spec is proving.
		now := time.Now().Truncate(time.Second)
		reconciler := &StorageCheckpointPolicyReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: &stubEvents{},
		}
		reconciler.samples.append(larger.UID, measure.Sample{
			Time: now.Add(-20 * time.Second), Fetched: now.Add(-20 * time.Second), UsedBytes: 800,
		})
		reconciler.samples.append(larger.UID, measure.Sample{
			Time: now.Add(-10 * time.Second), Fetched: now.Add(-10 * time.Second), UsedBytes: 900,
		})

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		first := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, key, first)).To(Succeed())
		Expect(first.Status.Phase).To(Equal("Normal"))

		// Lower the ceiling below the projected TTE: same samples, no new
		// fetch, but the level must still escalate and be written.
		ceiling := int64(1100)
		first.Spec.PolicyThresholdBytes = &ceiling
		Expect(k8sClient.Update(ctx, first)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		second := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, key, second)).To(Succeed())
		Expect(second.ResourceVersion).NotTo(Equal(first.ResourceVersion))
		Expect(second.Status.Phase).To(Equal("Critical"))
	})

	It("persists a pause confirmed on a tick with no new sample", func() {
		// A pause that succeeds on a watch-triggered tick (no new
		// sample, no level change) must still be written: act() decides
		// from the persisted Paused flag, so a discarded confirmation
		// is re-issued on the next poll — and a duplicate resume
		// restarts the app's ramp. The flaky app fails its first
		// pause, then succeeds. The Pod needs a PodIP and the Policy
		// an app port, or act() returns early.
		big := newPod("big-pause", "1Gi")
		Expect(k8sClient.Create(ctx, big)).To(Succeed())
		big.Status.PodIP = testPodIP
		Expect(k8sClient.Status().Update(ctx, big)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, big, client.GracePeriodSeconds(0)))).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: big.Name}, &corev1.Pod{})
				return apierrors.IsNotFound(err)
			}).Should(BeTrue())
		})

		// Second-aligned seed times, as the real sensor is (see the
		// first spec): 800 -> 900 MiB at 10 MiB/s against a 1Gi limit
		// is Critical, so act() pauses.
		now := time.Now().Truncate(time.Second)
		app := &flakyApp{}
		reconciler := &StorageCheckpointPolicyReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: &stubEvents{},
			App:      app,
		}
		reconciler.samples.append(big.UID, measure.Sample{
			Time: now.Add(-20 * time.Second), Fetched: now.Add(-20 * time.Second), UsedBytes: 800 << 20,
		})
		reconciler.samples.append(big.UID, measure.Sample{
			Time: now.Add(-10 * time.Second), Fetched: now.Add(-10 * time.Second), UsedBytes: 900 << 20,
		})
		pauseCalls := func() int {
			n := 0
			for _, c := range app.calls {
				if strings.HasPrefix(c, "pause ") {
					n++
				}
			}
			return n
		}

		// First tick: the pause fails, but the new sample opens the
		// gate, so status is written with Paused false.
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(pauseCalls()).To(Equal(1))

		first := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, key, first)).To(Succeed())
		Expect(first.Status.Phase).To(Equal("Critical"))
		Expect(first.Status.Paused).To(BeFalse())

		// Second tick, no new sample: the retry succeeds. The
		// confirmation must be persisted even though nothing else
		// changed.
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(pauseCalls()).To(Equal(2))

		second := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, key, second)).To(Succeed())
		Expect(second.Status.Paused).To(BeTrue())
		Expect(second.Status.PausedPodUID).To(Equal(string(big.UID)))

		// Third tick, a new sample arrives: the pause is already
		// confirmed, so act() must not call the app again.
		reconciler.samples.append(big.UID, measure.Sample{
			Time: now, Fetched: now, UsedBytes: 950 << 20,
		})
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(pauseCalls()).To(Equal(2))
	})

	It("clears status when no selected Pod has a sample", func() {
		now := time.Now()
		reconciler := &StorageCheckpointPolicyReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: &stubEvents{},
		}
		reconciler.samples.append(smaller.UID, measure.Sample{
			Time: now.Add(-10 * time.Second), Fetched: now.Add(-10 * time.Second), UsedBytes: 800,
		})
		reconciler.samples.append(smaller.UID, measure.Sample{
			Time: now, Fetched: now, UsedBytes: 900,
		})

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		// Seed an in-progress incident: a paused Pod with a checkpoint and
		// a cleanup in flight. The next reconcile must clear all of it.
		seeded := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, key, seeded)).To(Succeed())
		seeded.Status.Paused = true
		seeded.Status.PausedPodUID = string(smaller.UID)
		seeded.Status.RecoveryStartedAt = &metav1.Time{Time: now}
		seeded.Status.CheckpointGeneration = 1
		seeded.Status.CheckpointState = "creating"
		seeded.Status.CheckpointLevel = "transport"
		seeded.Status.CheckpointSizeBytes = 1234
		seeded.Status.CheckpointAttempts = 1
		seeded.Status.CheckpointError = "boom"
		seeded.Status.LastCheckpointGeneration = 1
		seeded.Status.CleanupState = stateFailed
		seeded.Status.CleanupAttempts = 2
		seeded.Status.CleanupError = "bam"
		seeded.Status.LastCleanupGeneration = 1
		seeded.Status.CleanupUsageBeforeBytes = 900
		seeded.Status.CleanupMeasured = true
		seeded.Status.LastCleanupReport = &storagev1alpha1.CleanupReport{
			CandidateBytes: 10, UnlinkedBytes: 5, HeldOpenBytes: 0, ReclaimedBytes: 5,
		}
		Expect(k8sClient.Status().Update(ctx, seeded)).To(Succeed())

		for _, pod := range []*corev1.Pod{smaller, larger} {
			Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: pod.Name}, &corev1.Pod{})
				return apierrors.IsNotFound(err)
			}).Should(BeTrue())
		}

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		updated := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
		Expect(updated.Status.ObservedPod).To(BeEmpty())
		Expect(updated.Status.ObservedUsageBytes).To(BeZero())
		Expect(updated.Status.VelocityBytesPerSec).To(BeZero())
		Expect(updated.Status.TimeToEvictionSeconds).To(BeNil())
		Expect(updated.Status.SampleCount).To(BeZero())
		Expect(updated.Status.MeasurementTime).To(BeNil())
		Expect(updated.Status.WindowSeconds).To(BeZero())
		Expect(updated.Status.Phase).To(Equal("Normal"))
		Expect(updated.Status.EstimateQuality).To(Equal(estimateInsufficient))
		Expect(updated.Status.Paused).To(BeFalse())
		Expect(updated.Status.PausedPodUID).To(BeEmpty())
		Expect(updated.Status.RecoveryStartedAt).To(BeNil())
		Expect(updated.Status.CheckpointGeneration).To(BeZero())
		Expect(updated.Status.CheckpointState).To(BeEmpty())
		Expect(updated.Status.CheckpointLevel).To(BeEmpty())
		Expect(updated.Status.CheckpointSizeBytes).To(BeZero())
		Expect(updated.Status.CheckpointAttempts).To(BeZero())
		Expect(updated.Status.CheckpointError).To(BeEmpty())
		Expect(updated.Status.LastCheckpointGeneration).To(BeZero())
		Expect(updated.Status.CleanupState).To(BeEmpty())
		Expect(updated.Status.CleanupAttempts).To(BeZero())
		Expect(updated.Status.CleanupError).To(BeEmpty())
		Expect(updated.Status.LastCleanupGeneration).To(BeZero())
		Expect(updated.Status.CleanupUsageBeforeBytes).To(BeZero())
		Expect(updated.Status.CleanupMeasured).To(BeFalse())
		Expect(updated.Status.LastCleanupReport).To(BeNil())
	})

	It("rejects an empty selector instead of matching every Pod", func() {
		empty := &storagev1alpha1.StorageCheckpointPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: testEmptySelector, Namespace: namespace},
			Spec: storagev1alpha1.StorageCheckpointPolicySpec{
				Selector: metav1.LabelSelector{},
				Storage: storagev1alpha1.StorageRef{
					Bucket: "mayday-checkpoints", Endpoint: "http://rgw", CredentialsSecret: "creds",
				},
				AppEndpoint: storagev1alpha1.AppEndpoint{Port: 8080},
			},
		}
		Expect(k8sClient.Create(ctx, empty)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, empty))).To(Succeed())
		})

		events := &stubEvents{}
		reconciler := &StorageCheckpointPolicyReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: events,
			Usage: stubUsage{
				smaller.UID: {UID: smaller.UID, Time: time.Now(), UsedBytes: 900, Measured: true},
			},
		}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: testEmptySelector, Namespace: namespace}})
		Expect(err).NotTo(HaveOccurred())

		updated := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: testEmptySelector, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ObservedPod).To(BeEmpty())
		Expect(events.messages).To(ContainElement(ContainSubstring("InvalidSelector")))
	})

	It("backs off when every node read fails", func() {
		reconciler := &StorageCheckpointPolicyReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: &stubEvents{},
			Usage:    failingUsage{err: errors.New("kubelet down")},
		}
		// The fixture Policy has no pollInterval, so the default 10s applies.
		result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(3 * 10 * time.Second))
	})

	It("publishes the least-squares velocity and TTE for the worst Pod", func() {
		now := time.Now().Truncate(time.Second)
		reconciler := &StorageCheckpointPolicyReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: &stubEvents{},
		}
		// 800 to 900 bytes in 10s against a 1000-byte limit: 10 B/s, 10s to go.
		reconciler.samples.append(smaller.UID, measure.Sample{
			Time: now.Add(-10 * time.Second), Fetched: now.Add(-10 * time.Second), UsedBytes: 800,
		})
		reconciler.samples.append(smaller.UID, measure.Sample{
			Time: now, Fetched: now, UsedBytes: 900,
		})

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		updated := &storagev1alpha1.StorageCheckpointPolicy{}
		Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
		Expect(updated.Status.ObservedPod).To(Equal("smaller"))
		Expect(updated.Status.ObservedUsageBytes).To(Equal(int64(900)))
		Expect(updated.Status.VelocityBytesPerSec).To(BeNumerically("~", 10, 1e-6))
		Expect(updated.Status.TimeToEvictionSeconds).NotTo(BeNil())
		// The TTE is computed from the projected usage, not the last reading:
		// the last sample is stamped at the start of this second and the
		// reconcile runs up to 2s later, so the projection shortens the 10s
		// reading-based TTE by the sub-2s age. It can only shorten it, never
		// lengthen it, while the Pod is still growing.
		Expect(*updated.Status.TimeToEvictionSeconds).To(BeNumerically(">", 8))
		Expect(*updated.Status.TimeToEvictionSeconds).To(BeNumerically("<=", 10))
		Expect(updated.Status.EstimateQuality).To(Equal("ok"))
		Expect(updated.Status.SampleCount).To(Equal(2))
		Expect(updated.Status.MeasurementTime).NotTo(BeNil())
		Expect(updated.Status.MeasurementTime.Time.Equal(now)).To(BeTrue())
		Expect(updated.Status.WindowSeconds).To(BeNumerically("~", 10, 1e-6))
		// 10s to the limit is inside T_required, so the warning rule says Critical.
		Expect(updated.Status.Phase).To(Equal("Critical"))
	})
})
