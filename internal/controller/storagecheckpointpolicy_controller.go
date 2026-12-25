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
	"fmt"
	"path/filepath"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storagev1alpha1 "github.com/Ru0k3/MAYDAY/api/v1alpha1"
	"github.com/Ru0k3/MAYDAY/internal/appclient"
	"github.com/Ru0k3/MAYDAY/internal/checkpoint"
	"github.com/Ru0k3/MAYDAY/internal/measure"
	"github.com/Ru0k3/MAYDAY/internal/predict"
)

const (
	// maxCheckpointAttempts stops endless retries after a backend failure.
	// Section 15 requires a retry cap and a log.
	maxCheckpointAttempts = 3
	// cleanupLeaseDuration gives the app time for one cleanup.
	// It must be longer than the tombstone grace period plus the delete pass.
	cleanupLeaseDuration = 2 * time.Minute
)

const (
	defaultPollInterval = 10 * time.Second
	// pauseRetryInterval sets the delay before a failed pause or resume retry.
	// Warning starts at about 47s of TTE for a 1GiB Pod.
	// Saving needs about 37s.
	// A full poll interval is 11s.
	// That delay uses too much decision margin.
	// A 2s retry is fast.
	// It also avoids a tight loop against a struggling app.
	pauseRetryInterval = 2 * time.Second
	// historyRetention sets how long a Pod series stays without a sample.
	historyRetention = 5 * time.Minute
	// estimateInsufficient gives the honest quality value when no estimate is possible.
	estimateInsufficient = predict.QualityInsufficient
	// recoverySettle sets the Recovery wait after reclamation.
	// Recovery then returns to Normal.
	// The wait covers the app resume ramp.
	//
	// shortcut: the contract has no ramp-complete signal.
	// Use a fixed window, not the actual app ramp length (Section 8.4).
	recoverySettle = 30 * time.Second
)

// sensorRefreshSeconds is the kubelet ephemeral-storage value change interval.
// The measured interval is about 90s on k3d.
// See docs/BUILD-NOTES.md.
// The fs-stats timestamp advances at each fetch.
// Thus, a timestamp never shows a reading as 90s old.
// The usedBytes value lags instead.
// It stays constant for ~80-160s.
// It then steps to a new value.
// Treat a value younger than one refresh cycle as current.
// Do not treat that value as stale.
// Measure the usedBytes step interval again after a cluster change.
// This value comes from measurement.
// It is not a Kubernetes law.
const sensorRefreshSeconds = 90

// warningConfig holds the warning budget.
// Benchmark 2 (docs/BUILD-NOTES.md) measured checkpoint create+upload+read-back.
// That work takes about 8.9 ms/MiB.
// The controller sizes Upload for each reconcile from the threshold.
// It calls WarningConfig.ForSize for this size.
// It does not use a fixed guess.
// Step 7 timing runs also measured Pause and Cleanup.
// The slowest pause in three Warning runs took 0.87ms.
// The slowest cleanup in those runs took 2.06s.
// The budget uses 1ms for Pause and 3s for Cleanup.
// Checkpoint, Verify, Buffer, and the decision margin remain estimates.
//
// Keep Cleanup at 3s.
// This decision dates from 10 Dec 2026.
// See docs/BUILD-NOTES.md.
// An earlier proposal used 8s for a node-wide API stall.
// No test measured an 8s cleanup.
// The stall run cleanup took 0.66ms from the replay cache.
// The manager lost leader election and exited during that stall.
// That API-layer event could affect any phase.
// It did not measure cleanup duration.
// Buffer (10s) and the decision margin (10s) cover stall risk.
// Cleanup does not cover stall risk.
// Cleanup is only a planning number.
// It sizes the bands through Required.Total.
// The 90s cleanupTimeout in internal/appclient bounds the cleanup call.
// That call also uses replay.
var warningConfig = predict.WarningConfig{
	Required: predict.Required{
		Pause:      time.Millisecond,
		Checkpoint: 10 * time.Second,
		// ForSize sets Upload for each reconcile.
		// Zero here means unset.
		Upload:  0,
		Verify:  5 * time.Second,
		Cleanup: 3 * time.Second,
		Buffer:  10 * time.Second,
	},
	DecisionMargin: 10 * time.Second,
}

// These constants hold the Policy status state strings.
// Keep them in one place.
// A typo can create a false new state.
const (
	stateVerified = "verified"
	stateFailed   = "failed"
	stateDone     = "done"
)

// EventRecorder lists the one controller-runtime recorder method that MAYDAY uses.
// Tests can use a four-line stub.
// Tests do not need the full interface.
type EventRecorder interface {
	Eventf(regarding runtime.Object, related runtime.Object, eventtype, reason, action, note string, args ...any)
}

// App defines the Section 11 app contract.
// A nil App disables pause, resume, and checkpointing.
type App interface {
	Pause(ctx context.Context, ep appclient.Endpoint, incidentID string) error
	Resume(ctx context.Context, ep appclient.Endpoint, incidentID string) error
	Checkpoint(ctx context.Context, ep appclient.Endpoint, req appclient.CheckpointRequest) (appclient.CheckpointStatus, error)
	CleanupCandidates(ctx context.Context, ep appclient.Endpoint, generation int64) (appclient.CleanupManifest, error)
	Cleanup(ctx context.Context, ep appclient.Endpoint, req appclient.CleanupRequest) (appclient.CleanupResult, error)
}

type StorageCheckpointPolicyReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// Usage reads ephemeral-storage usage.
	// Nil disables sampling.
	// Use nil in tests only.
	Usage measure.Provider
	// Recorder emits Kubernetes events.
	// The controller accepts a nil Recorder.
	Recorder EventRecorder
	// App calls the app contract.
	// Nil disables pause and resume.
	// Use nil in tests only.
	App App

	samples sampleStore
}

// +kubebuilder:rbac:groups=storage.mayday.dev,resources=storagecheckpointpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.mayday.dev,resources=storagecheckpointpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes/proxy,verbs=get
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile samples the Policy Pods.
// It writes the worst Pod to status.
// It acts when the phase changes.
// It pauses first.
// At Critical, it then makes a verified checkpoint.
// It cleans the verified generation before any resume.
func (r *StorageCheckpointPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	policy := &storagev1alpha1.StorageCheckpointPolicy{}
	if err := r.Get(ctx, req.NamespacedName, policy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	interval := defaultPollInterval
	if policy.Spec.PollInterval != "" {
		parsed, err := time.ParseDuration(policy.Spec.PollInterval)
		switch {
		case err != nil || parsed <= 0:
			log.Error(err, "Invalid pollInterval, using default", "pollInterval", policy.Spec.PollInterval)
			r.event(policy, corev1.EventTypeWarning, "InvalidPollInterval",
				fmt.Sprintf("pollInterval %q is not a positive duration; using %s", policy.Spec.PollInterval, defaultPollInterval))
		default:
			interval = parsed
		}
	}

	selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.Selector)
	if err != nil {
		log.Error(err, "Invalid Pod selector")
		r.event(policy, corev1.EventTypeWarning, "InvalidSelector", err.Error())
		return ctrl.Result{RequeueAfter: interval}, nil
	}
	if selector.Empty() {
		err := fmt.Errorf("selector is empty; it would match every Pod in the namespace")
		log.Error(err, "Invalid Pod selector")
		r.event(policy, corev1.EventTypeWarning, "InvalidSelector", err.Error())
		return ctrl.Result{RequeueAfter: interval}, nil
	}

	// Read the watch-fed cache.
	// Do not list from the API on each tick.
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(policy.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return ctrl.Result{}, err
	}

	measurementFailed := r.sample(ctx, policy, pods.Items, interval)
	// Prune here, not in sample.
	// sample returns early when Usage is nil.
	// Prune still removes dead Pod series on that path.
	// Dead Pod series must not leak.
	r.samples.prune(time.Now().Add(-historyRetention))
	pauseRetry := r.publishWorst(ctx, policy, pods.Items, interval)

	// Back off after a measurement failure.
	// Use three poll intervals.
	// This limit bounds warning events and API load.
	// Without backoff, the controller polls a dead node at full rate.
	// A failed pause or resume overrides the backoff.
	// The app needs that call now.
	// Each poll interval of delay uses decision margin.
	requeue := interval
	if measurementFailed {
		requeue = 3 * interval
	}
	if pauseRetry && pauseRetryInterval < requeue {
		requeue = pauseRetryInterval
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// sample polls the Summary API once for each due node.
// A due node has at least one due Pod.
// sample then appends one sample for each Pod.
// Cost scales by node, not by Pod.
// sample reports any node read failure.
// Reconcile uses that report to back off.
func (r *StorageCheckpointPolicyReconciler) sample(ctx context.Context, policy *storagev1alpha1.StorageCheckpointPolicy, pods []corev1.Pod, interval time.Duration) bool {
	if r.Usage == nil {
		return false
	}
	log := logf.FromContext(ctx)
	now := time.Now()

	dueByNode := map[string][]corev1.Pod{}
	for _, pod := range pods {
		if pod.Spec.NodeName == "" {
			continue
		}
		if latest, ok := r.samples.latest(pod.UID); ok && now.Sub(latest.Fetched) < interval {
			continue
		}
		dueByNode[pod.Spec.NodeName] = append(dueByNode[pod.Spec.NodeName], pod)
	}

	failed := false
	for node, nodePods := range dueByNode {
		usage, err := r.Usage.PodUsage(ctx, node)
		if err != nil {
			log.Error(err, "Could not read kubelet Summary API", "node", node)
			r.event(policy, corev1.EventTypeWarning, "MeasurementFailed", fmt.Sprintf("node %s: %v", node, err))
			failed = true
			continue
		}
		for _, pod := range nodePods {
			reading, ok := usage[pod.UID]
			if !ok || !reading.Measured {
				log.V(1).Info("No ephemeral-storage reading for Pod", "pod", pod.Name, "uid", pod.UID, "node", node)
				continue
			}
			r.samples.append(pod.UID, measure.Sample{Time: reading.Time, Fetched: now, UsedBytes: reading.UsedBytes})
			log.V(1).Info("Sampled Pod storage", "pod", pod.Name, "uid", pod.UID,
				"usedBytes", reading.UsedBytes, "kubeletTime", reading.Time)
		}
	}

	return failed
}

// publishWorst writes the worst Pod to status.
// It also writes the least-squares estimate.
// Write status only after one of four events.
// The events are a new sample, a level change, and a worst-Pod change.
// A confirmed pause or resume is the fourth event.
// The projected TTE moves with the wall clock at each reconcile.
// A write on each estimate change creates a reconcile loop.
// The write triggers a watch event.
// That event starts another reconcile.
// That reconcile writes again.
// The laptop cluster made 59 writes in one second.
// The level still uses the projected TTE at each tick.
// Thus, the controller still writes a projection-driven level change between polls.
// Checkpoint and cleanup progress do not open the write gate.
// The next poll tick derives that progress again.
// A new sample opens the gate at that tick.
// A failing checkpoint adds one attempt at each tick.
// That progress would restart the loop.
// Pause and resume confirmation does open the gate.
// act() calls the app only when wantPaused changes.
// After the controller saves the confirmation, confirmed == wantPaused.
// The next tick then makes no app call.
// Thus, this path cannot loop.
// Without this event, the controller discards a successful no-sample pause.
// It issues that pause again at the next poll.
// A duplicate resume also restarts the app ramp.
// publishWorst reports a failed pause or resume call.
// Reconcile then retries after pauseRetryInterval, not the poll interval.
func (r *StorageCheckpointPolicyReconciler) publishWorst(ctx context.Context, policy *storagev1alpha1.StorageCheckpointPolicy, pods []corev1.Pod, interval time.Duration) bool {
	log := logf.FromContext(ctx)
	now := time.Now()

	pick, found := r.selectWorst(policy, pods, interval)
	worst, usedBytes := pick.pod, pick.usedBytes
	status := policy.Status.DeepCopy()

	// No Pod is selected.
	// The incident ends with the Pod.
	// Clearing status is the write.
	// The next reconcile then finds nothing to clear.
	// Status writes then stop.
	retrySoon := false
	if !found {
		if !clearStaleStatus(status) {
			return false
		}
	} else {
		window := r.samples.window(worst.UID)
		// (a) A new sample arrived for the worst Pod.
		// The newest sample kubelet time differs from the published MeasurementTime.
		// Each fetch gives a fresh timestamp.
		// Thus, this check fires at each poll.
		// It never fires for a watch-triggered extra reconcile.
		newSample := status.MeasurementTime == nil ||
			!window[len(window)-1].Time.Equal(status.MeasurementTime.Time)
		// (c) The worst Pod is different.
		podChanged := status.ObservedPod != worst.Name
		if podChanged {
			if status.ObservedPod != "" {
				r.event(policy, corev1.EventTypeNormal, "WorstPodChanged",
					fmt.Sprintf("worst Pod changed from %s to %s", status.ObservedPod, worst.Name))
			}
			status.ObservedPod = worst.Name
		}
		status.ObservedUsageBytes = usedBytes

		threshold := pick.threshold
		// selectWorst already estimated each matching Pod.
		// See selectWorst for the stale and projection rules.
		// Reuse its estimate for the selected Pod.
		// Do not estimate that Pod twice.
		estimate := pick.estimate
		if estimate.ProjectedUsageBytes != usedBytes {
			log.V(1).Info("Projected Pod storage forward to now",
				"pod", worst.Name, "projectedBytes", estimate.ProjectedUsageBytes,
				"readingBytes", usedBytes, "ageSeconds", estimate.ProjectionAgeSeconds,
				"velocityBytesPerSec", estimate.VelocityBytesPerSec)
		}

		status.VelocityBytesPerSec = estimate.VelocityBytesPerSec
		status.TimeToEvictionSeconds = estimate.TimeToThresholdSeconds
		status.EstimateQuality = estimate.Quality
		status.SampleCount = estimate.SampleCount
		measurementTime := metav1.NewTime(window[len(window)-1].Time)
		status.MeasurementTime = &measurementTime
		status.WindowSeconds = estimate.WindowSeconds

		// Track checkpoint and cleanup progress for pause, checkpoint, and cleanup.
		// Each action can then see its own changes.
		// This progress does not open the write gate.
		// The next poll tick derives it again.
		// A new sample opens the gate at that tick.
		actionChanged := false
		verifyReclamation(status, &actionChanged)

		// shortcut: only the Pod-limit risk path works now.
		// Node pressure needs verified kubelet thresholds (Sections 5.2 and 14.4).
		oldLevel := predict.Level(status.Phase)
		if oldLevel == "" {
			oldLevel = predict.LevelNormal
		}
		nextLevel := predict.NextLevel(oldLevel, predict.Risk{
			// Decide the level from projected usage, not the last reading.
			// The reading value can be ~90s old.
			// Its timestamp is fresh, but its value lags.
			// The projected value estimates the Pod usage now.
			// status.ObservedUsageBytes keeps the reading itself.
			// Use the projection only as a decision input.
			// Do not treat the projection as a measurement.
			UsageBytes:             estimate.ProjectedUsageBytes,
			ThresholdBytes:         threshold,
			TimeToThresholdSeconds: estimate.TimeToThresholdSeconds,
			Quality:                estimate.Quality,
		}, warningConfig.ForSize(threshold))
		nextLevel = holdIncompleteIntervention(oldLevel, nextLevel, status)
		nextLevel, enteredRecovery := applyRecovery(oldLevel, nextLevel, status, now)
		if enteredRecovery {
			started := metav1.NewTime(now)
			status.RecoveryStartedAt = &started
		}
		// (b) The level changed.
		// The projected TTE moves between polls.
		// This check writes a projection-driven level rise to status.
		// It works when no new sample arrived.
		levelChanged := predict.Level(status.Phase) != nextLevel
		if levelChanged {
			status.Phase = string(nextLevel)
			if oldLevel != nextLevel {
				beginNewGeneration(status, nextLevel)
				eventType := corev1.EventTypeNormal
				if nextLevel == predict.LevelWarning || nextLevel == predict.LevelCritical {
					eventType = corev1.EventTypeWarning
				}
				r.event(policy, eventType, "PhaseChanged",
					fmt.Sprintf("phase changed from %s to %s", oldLevel, nextLevel))
			}
		}
		// Run pause and resume checks at each tick.
		// Do not run them only at phase changes.
		// Retry a failed call after pauseRetryInterval.
		// Continue retries until the app confirms.
		// That confirmation opens the write gate.
		// See the publishWorst comment.
		// Checkpoint and cleanup progress do not open the gate.
		pauseChanged := false
		retrySoon = r.act(ctx, policy, status, worst, nextLevel, &pauseChanged)
		r.manageCheckpoint(ctx, policy, status, worst, nextLevel, &actionChanged)

		if !newSample && !podChanged && !levelChanged && !pauseChanged {
			return retrySoon
		}
	}

	policy.Status = *status
	if err := r.Status().Update(ctx, policy); err != nil {
		log.Error(err, "Could not update Policy status")
		r.event(policy, corev1.EventTypeWarning, "StatusUpdateFailed", err.Error())
		return retrySoon
	}
	log.Info("Updated Policy status", "pod", status.ObservedPod, "usedBytes", status.ObservedUsageBytes,
		"velocityBytesPerSec", status.VelocityBytesPerSec, "tteSeconds", status.TimeToEvictionSeconds)
	return retrySoon
}

// clearStaleStatus resets Policy status when no Pod is selected.
// A gone Pod then holds no status or actions.
// A replacement Pod starts a new incident.
// It does not inherit the old checkpoint, cleanup, or pause state.
// clearStaleStatus reports any change.
func clearStaleStatus(status *storagev1alpha1.StorageCheckpointPolicyStatus) bool {
	changed := false
	// The selected Pods are gone or have no sample.
	// Stale estimates must not look healthy.
	// The incident ends with the Pod.
	clear := status.ObservedPod != "" ||
		status.ObservedUsageBytes != 0 ||
		status.VelocityBytesPerSec != 0 ||
		status.TimeToEvictionSeconds != nil ||
		status.SampleCount != 0 ||
		status.MeasurementTime != nil ||
		status.WindowSeconds != 0 ||
		status.Phase != string(predict.LevelNormal) ||
		status.Paused || status.PausedPodUID != "" ||
		status.RecoveryStartedAt != nil ||
		status.CheckpointGeneration != 0 || status.CheckpointState != "" ||
		status.CheckpointLevel != "" || status.CheckpointSizeBytes != 0 ||
		status.CheckpointAttempts != 0 || status.CheckpointError != "" ||
		status.LastCheckpointGeneration != 0 ||
		status.CleanupState != "" || status.CleanupAttempts != 0 ||
		status.CleanupError != "" || status.LastCleanupGeneration != 0 ||
		status.CleanupUsageBeforeBytes != 0 || status.CleanupMeasured ||
		status.LastCleanupReport != nil
	if clear {
		status.ObservedPod = ""
		status.ObservedUsageBytes = 0
		status.VelocityBytesPerSec = 0
		status.TimeToEvictionSeconds = nil
		status.SampleCount = 0
		status.MeasurementTime = nil
		status.WindowSeconds = 0
		status.Phase = string(predict.LevelNormal)
		status.Paused = false
		status.PausedPodUID = ""
		status.RecoveryStartedAt = nil
		status.CheckpointGeneration = 0
		status.CheckpointState = ""
		status.CheckpointLevel = ""
		status.CheckpointSizeBytes = 0
		status.CheckpointAttempts = 0
		status.CheckpointError = ""
		status.LastCheckpointGeneration = 0
		status.CleanupState = ""
		status.CleanupAttempts = 0
		status.CleanupError = ""
		status.LastCleanupGeneration = 0
		status.CleanupUsageBeforeBytes = 0
		status.CleanupMeasured = false
		status.LastCleanupReport = nil
		changed = true
	}
	if status.EstimateQuality != estimateInsufficient {
		status.EstimateQuality = estimateInsufficient
		changed = true
	}
	return changed
}

// manageCheckpoint starts or polls the Section 9 checkpoint.
// It runs at Warning or a worse level.
// Pause runs first at that phase change.
// The app then quiesces and makes the checkpoint.
// Checkpoint bytes never pass through the controller.
// This function sends the instruction.
// It reads back a manifest.
// Section 9.2 verifies that manifest.
// Later steps can rely on the manifest only after that check.
func (r *StorageCheckpointPolicyReconciler) manageCheckpoint(ctx context.Context, policy *storagev1alpha1.StorageCheckpointPolicy, status *storagev1alpha1.StorageCheckpointPolicyStatus, pod corev1.Pod, level predict.Level, changed *bool) {
	if r.App == nil || (level != predict.LevelWarning && level != predict.LevelCritical) ||
		policy.Spec.AppEndpoint.Port == 0 || pod.Status.PodIP == "" {
		return
	}
	// A verified generation can still need a cleanup retry.
	// Run that retry here.
	// Without this path, cleanup runs only at checkpoint verification.
	// A transient failure then never reaches the attempt cap.
	if status.CheckpointState == stateVerified && status.LastCheckpointGeneration >= status.CheckpointGeneration {
		if gen := status.LastCheckpointGeneration; status.LastCleanupGeneration < gen {
			status.CleanupUsageBeforeBytes = status.ObservedUsageBytes
			status.CleanupMeasured = false
			r.manageCleanup(ctx, policy, status, pod, gen, changed)
		}
		return
	}
	// Give a failing backend a capped number of attempts.
	// Then keep the Pod paused.
	// Keep the failure visible in status (Section 15).
	if status.CheckpointState == stateFailed && status.CheckpointAttempts >= maxCheckpointAttempts {
		return
	}

	gen := status.CheckpointGeneration
	if gen <= status.LastCheckpointGeneration {
		gen = status.LastCheckpointGeneration + 1
		if status.CheckpointGeneration != gen {
			status.CheckpointAttempts = 0
		}
	}

	ep := appclient.Endpoint{
		PodIP:    pod.Status.PodIP,
		Port:     policy.Spec.AppEndpoint.Port,
		BasePath: policy.Spec.AppEndpoint.BasePath,
	}
	report, err := r.App.Checkpoint(ctx, ep, appclient.CheckpointRequest{
		IncidentID: fmt.Sprintf("%s/checkpoint/%d", policy.UID, gen),
		Generation: gen,
		Bucket:     policy.Spec.Storage.Bucket,
		Endpoint:   policy.Spec.Storage.Endpoint,
	})

	setInt64(&status.CheckpointGeneration, gen, changed)
	if err != nil {
		setString(&status.CheckpointState, stateFailed, changed)
		setString(&status.CheckpointError, err.Error(), changed)
		status.CheckpointAttempts++
		*changed = true
		r.event(policy, corev1.EventTypeWarning, "CheckpointFailed",
			fmt.Sprintf("generation %d attempt %d: %v", gen, status.CheckpointAttempts, err))
		return
	}

	level2, verifyErr := checkpoint.Verify(report, checkpoint.Expect{Generation: gen, WorkloadID: string(pod.UID)})
	if verifyErr != nil {
		setString(&status.CheckpointState, stateFailed, changed)
		setString(&status.CheckpointError, verifyErr.Error(), changed)
		status.CheckpointAttempts++
		*changed = true
		r.event(policy, corev1.EventTypeWarning, "CheckpointRejected",
			fmt.Sprintf("generation %d: %v", gen, verifyErr))
		return
	}

	setString(&status.CheckpointState, report.State, changed)
	setString(&status.CheckpointLevel, level2.String(), changed)
	setInt64(&status.CheckpointSizeBytes, report.SizeBytes, changed)
	setString(&status.CheckpointError, "", changed)

	if level2.AtLeast(checkpoint.LevelRestore) {
		setString(&status.CheckpointState, stateVerified, changed)
		setInt64(&status.LastCheckpointGeneration, gen, changed)
		status.CheckpointAttempts = 0
		*changed = true
		r.event(policy, corev1.EventTypeNormal, "CheckpointVerified",
			fmt.Sprintf("generation %d verified at level %s (%d bytes)", gen, level2, report.SizeBytes))

		// Run cleanup once for each verified generation.
		// Run it before any resume.
		if status.LastCleanupGeneration < gen {
			status.CleanupUsageBeforeBytes = status.ObservedUsageBytes
			status.CleanupMeasured = false
			r.manageCleanup(ctx, policy, status, pod, gen, changed)
		}
	}
}

// manageCleanup asks the app for its candidate manifest.
// It sends only approved candidates back to the app.
// It sends them under a fencing lease.
// It records the four-number reclamation report (Section 10).
func (r *StorageCheckpointPolicyReconciler) manageCleanup(ctx context.Context, policy *storagev1alpha1.StorageCheckpointPolicy, status *storagev1alpha1.StorageCheckpointPolicyStatus, pod corev1.Pod, gen int64, changed *bool) {
	if r.App == nil || policy.Spec.AppEndpoint.Port == 0 || pod.Status.PodIP == "" {
		return
	}
	if status.CheckpointState != stateVerified || status.LastCheckpointGeneration < gen {
		return
	}
	if status.CleanupState == stateFailed && status.CleanupAttempts >= maxCheckpointAttempts {
		return
	}

	ep := appclient.Endpoint{
		PodIP:    pod.Status.PodIP,
		Port:     policy.Spec.AppEndpoint.Port,
		BasePath: policy.Spec.AppEndpoint.BasePath,
	}
	manifest, err := r.App.CleanupCandidates(ctx, ep, gen)
	if err != nil {
		r.cleanupFailed(policy, status, gen, fmt.Errorf("candidate manifest: %w", err))
		*changed = true
		return
	}
	if manifest.Generation != gen {
		r.cleanupFailed(policy, status, gen,
			fmt.Errorf("manifest is for generation %d, want %d", manifest.Generation, gen))
		*changed = true
		return
	}

	var approved []appclient.CleanupCandidate
	for _, c := range manifest.Candidates {
		if !c.Approved || c.Generation != gen {
			continue
		}
		// The executor enforces the same rules.
		// Never send a path that is not local.
		// A bad manifest then cannot widen the affected area.
		if !filepath.IsLocal(c.Path) {
			r.event(policy, corev1.EventTypeWarning, "CleanupCandidateRejected",
				fmt.Sprintf("generation %d: refusing non-local path %q", gen, c.Path))
			continue
		}
		if c.WorkloadID != "" && c.WorkloadID != string(pod.UID) {
			r.event(policy, corev1.EventTypeWarning, "CleanupCandidateRejected",
				fmt.Sprintf("generation %d: candidate for workload %q, not %q", gen, c.WorkloadID, pod.UID))
			continue
		}
		// The manifest base directory lets the controller check root membership.
		// The controller does this check itself.
		// An app can offer candidates outside the roots.
		// That app can also fail to enforce the roots.
		// Such candidates still cannot get approval.
		// A manifest without an absolute base directory keeps the old behaviour.
		// The roots still go to the app.
		// The app then enforces the roots.
		if len(policy.Spec.CleanupRoots) > 0 && filepath.IsAbs(manifest.BaseDir) &&
			!appclient.CandidateUnderRoots(policy.Spec.CleanupRoots, manifest.BaseDir, c.Path) {
			r.event(policy, corev1.EventTypeWarning, "CleanupCandidateRejected",
				fmt.Sprintf("generation %d: candidate %q resolves outside the cleanup roots", gen, c.Path))
			continue
		}
		approved = append(approved, c)
	}

	// Keep the lease ID stable for each Policy and generation.
	// A retry after a timeout must find the first successful call (Section 11).
	lease := appclient.CleanupLease{
		ID:         fmt.Sprintf("%s/%d", policy.UID, gen),
		ExpiresAt:  time.Now().Add(cleanupLeaseDuration).UTC(),
		Generation: gen,
	}
	result, err := r.App.Cleanup(ctx, ep, appclient.CleanupRequest{
		IncidentID: fmt.Sprintf("%s/cleanup/%d", policy.UID, gen),
		Lease:      lease,
		Candidates: approved,
		// Send the roots to the app again.
		// The app enforces them at execution time.
		// The controller already refused candidates outside the roots.
		// It did that check when the manifest gave a base directory.
		// The app checks the roots against its own directory again.
		// It does this check before tombstoning.
		Roots: policy.Spec.CleanupRoots,
	})
	if err != nil {
		r.cleanupFailed(policy, status, gen, err)
		*changed = true
		return
	}
	if result.LeaseID != lease.ID {
		r.cleanupFailed(policy, status, gen,
			fmt.Errorf("stale cleanup report: lease %q, want %q", result.LeaseID, lease.ID))
		*changed = true
		return
	}
	if result.CandidateBytes < 0 || result.UnlinkedBytes < 0 || result.HeldOpenBytes < 0 ||
		result.HeldOpenBytes > result.UnlinkedBytes || result.ReclaimedBytes < 0 {
		r.cleanupFailed(policy, status, gen, fmt.Errorf("impossible reclamation report: %+v", result))
		*changed = true
		return
	}

	setInt64(&status.LastCleanupGeneration, gen, changed)
	setString(&status.CleanupState, stateDone, changed)
	setString(&status.CleanupError, "", changed)
	status.CleanupAttempts = 0
	status.LastCleanupReport = &storagev1alpha1.CleanupReport{
		CandidateBytes: result.CandidateBytes,
		UnlinkedBytes:  result.UnlinkedBytes,
		HeldOpenBytes:  result.HeldOpenBytes,
		ReclaimedBytes: result.ReclaimedBytes,
	}
	*changed = true
	r.event(policy, corev1.EventTypeNormal, "CleanupCompleted",
		fmt.Sprintf("generation %d: candidates=%d unlinked=%d heldOpen=%d reclaimed=%d",
			gen, result.CandidateBytes, result.UnlinkedBytes, result.HeldOpenBytes, result.ReclaimedBytes))
}

func (r *StorageCheckpointPolicyReconciler) cleanupFailed(policy *storagev1alpha1.StorageCheckpointPolicy, status *storagev1alpha1.StorageCheckpointPolicyStatus, gen int64, err error) {
	status.CleanupState = stateFailed
	status.CleanupError = err.Error()
	status.CleanupAttempts++
	r.event(policy, corev1.EventTypeWarning, "CleanupFailed",
		fmt.Sprintf("generation %d attempt %d: %v", gen, status.CleanupAttempts, err))
}

func setString(dst *string, v string, changed *bool) {
	if *dst != v {
		*dst = v
		*changed = true
	}
}

func setInt64(dst *int64, v int64, changed *bool) {
	if *dst != v {
		*dst = v
		*changed = true
	}
}

// verifyReclamation replaces the app filesystem estimate.
// It uses the drop from the Summary API instead.
// Section 10.6 uses that drop as the headline number.
//
// shortcut: assign the drop to the last cleanup for the same Pod.
// Multi-Pod attribution waits for per-Pod cleanup state.
func verifyReclamation(status *storagev1alpha1.StorageCheckpointPolicyStatus, changed *bool) {
	if status.CleanupState != stateDone || status.CleanupMeasured || status.LastCleanupReport == nil || status.CleanupUsageBeforeBytes <= 0 {
		return
	}
	after := status.ObservedUsageBytes
	if after >= status.CleanupUsageBeforeBytes {
		// The controller sees no drop.
		// If the app reported zero reclaimed bytes, no drop remains to wait for.
		// The files are already unlinked, or no files needed deletion.
		// Waiting would keep the Pod paused forever.
		// Recovery needs CleanupMeasured.
		// The next generation also needs CleanupMeasured.
		// Accept the app zero value.
		// Mark cleanup as measured.
		// If the app reported more than zero, the Summary sample is stale.
		// That sample steps at ~90s intervals.
		// The drop is still coming.
		if status.LastCleanupReport.ReclaimedBytes == 0 {
			status.CleanupMeasured = true
			*changed = true
		}
		return
	}
	// Use the Summary API value as the headline number.
	// Keep the app unlinked bytes in a separate field.
	// Accounting can disagree with the filesystem.
	status.LastCleanupReport.ReclaimedBytes = status.CleanupUsageBeforeBytes - after
	status.CleanupMeasured = true
	*changed = true
}

// act moves the app pause state toward the current level need.
// Pause starts at Warning.
// A paused app stays paused through Notice.
// Recovery resumes the app.
// The app ramp can then run.
// A new risk pauses the app again (Section 8.4).
//
// act runs at each reconcile, not only at phase changes.
// status.Paused records the last confirmed pause.
// status.PausedPodUID scopes that record to the confirming Pod.
// These status fields are the durable record.
// act retries a failed call.
// It does not wait for the next phase change.
// act reports a failed call.
// Reconcile then retries after pauseRetryInterval.
// It does not wait for a full poll interval.
//
// shortcut: act only on the worst Pod.
// Resume only that Pod.
// rankBefore picks the worst Pod by TTE first.
// Stickiness applies during an active incident.
// Thus, a paused Pod usually stays worst until its incident ends.
// A Critical challenger can take over with a much smaller TTE.
// The paused Pod then stays paused.
// It stays paused until it becomes worst again.
// Per-Pod action tracking needs per-Pod status.
// v0.1 has no per-Pod status.
func (r *StorageCheckpointPolicyReconciler) act(ctx context.Context, policy *storagev1alpha1.StorageCheckpointPolicy, status *storagev1alpha1.StorageCheckpointPolicyStatus, pod corev1.Pod, level predict.Level, changed *bool) bool {
	if r.App == nil || policy.Spec.AppEndpoint.Port == 0 || pod.Status.PodIP == "" {
		return false
	}
	ep := appclient.Endpoint{
		PodIP:    pod.Status.PodIP,
		Port:     policy.Spec.AppEndpoint.Port,
		BasePath: policy.Spec.AppEndpoint.BasePath,
	}

	confirmed := status.Paused && status.PausedPodUID == string(pod.UID)
	wantPaused := level == predict.LevelWarning || level == predict.LevelCritical ||
		(confirmed && level == predict.LevelNotice)
	if wantPaused == confirmed {
		return false
	}

	incidentID := fmt.Sprintf("%s/%s/%d", policy.UID, level, time.Now().UnixNano())
	if wantPaused {
		if err := r.App.Pause(ctx, ep, incidentID); err != nil {
			r.event(policy, corev1.EventTypeWarning, "PauseFailed",
				fmt.Sprintf("could not pause %s: %v", pod.Name, err))
			return true
		}
		status.Paused = true
		status.PausedPodUID = string(pod.UID)
		*changed = true
		r.event(policy, corev1.EventTypeNormal, "Paused",
			fmt.Sprintf("paused %s for incident %s", pod.Name, incidentID))
		return false
	}
	if err := r.App.Resume(ctx, ep, incidentID); err != nil {
		r.event(policy, corev1.EventTypeWarning, "ResumeFailed",
			fmt.Sprintf("could not resume %s: %v", pod.Name, err))
		return true
	}
	status.Paused = false
	status.PausedPodUID = ""
	*changed = true
	r.event(policy, corev1.EventTypeNormal, "Resumed",
		fmt.Sprintf("resumed %s for incident %s", pod.Name, incidentID))
	return false
}

// beginNewGeneration moves to a new checkpoint generation.
// It runs when a new crisis follows a completed reclamation.
// The previous generation is verified.
// Its files are gone.
// Reuse of that generation would skip checkpoint and cleanup.
func beginNewGeneration(status *storagev1alpha1.StorageCheckpointPolicyStatus, level predict.Level) bool {
	if level != predict.LevelWarning && level != predict.LevelCritical {
		return false
	}
	if status.CheckpointState != stateVerified || status.CleanupState != stateDone ||
		!status.CleanupMeasured || status.LastCleanupGeneration < status.CheckpointGeneration {
		return false
	}
	status.CheckpointGeneration++
	status.CheckpointState = ""
	status.CheckpointError = ""
	status.CheckpointAttempts = 0
	status.CleanupState = ""
	status.CleanupError = ""
	status.CleanupAttempts = 0
	status.CleanupMeasured = false
	status.RecoveryStartedAt = nil
	return true
}

// holdIncompleteIntervention keeps a paused workload paused.
// It holds the pause during a flat reading.
// It holds until checkpoint verification and cleanup finish (Section 7).
// A lull during a long checkpoint is not recovery.
// Resume during that lull would restart the fill.
// It would also certify a checkpoint without current app confirmation.
func holdIncompleteIntervention(old, next predict.Level, status *storagev1alpha1.StorageCheckpointPolicyStatus) predict.Level {
	if old != predict.LevelWarning && old != predict.LevelCritical {
		return next
	}
	if status.CheckpointGeneration == 0 {
		return next
	}
	complete := status.CheckpointState == stateVerified &&
		status.LastCleanupGeneration >= status.CheckpointGeneration &&
		status.CleanupMeasured
	if complete || phaseSeverity(next) >= phaseSeverity(old) {
		return next
	}
	return old
}

func phaseSeverity(level predict.Level) int {
	switch level {
	case predict.LevelCritical:
		return 3
	case predict.LevelWarning:
		return 2
	case predict.LevelNotice:
		return 1
	default:
		return 0
	}
}

// applyRecovery adds the Section 7 Recovery state to the prediction.
// Recovery is the resume ramp, not a risk level.
// It starts after measured reclamation and cleared risk.
// It ends after the settle window.
// The app can ramp back on its own during that window.
func applyRecovery(old, next predict.Level, status *storagev1alpha1.StorageCheckpointPolicyStatus, now time.Time) (predict.Level, bool) {
	cleared := next == predict.LevelNormal || next == predict.LevelNotice
	if (old == predict.LevelWarning || old == predict.LevelCritical) &&
		status.CleanupState == stateDone && status.CleanupMeasured &&
		status.LastCleanupGeneration >= status.CheckpointGeneration && cleared {
		return predict.LevelRecovery, true
	}
	if old == predict.LevelRecovery && next == predict.LevelRecovery &&
		status.RecoveryStartedAt != nil && now.Sub(status.RecoveryStartedAt.Time) >= recoverySettle {
		return predict.LevelNormal, false
	}
	return next, false
}

// thresholdBytes returns the lower value.
// It compares the Pod limit with the Policy ceiling.
func thresholdBytes(policy *storagev1alpha1.StorageCheckpointPolicy, pod corev1.Pod) int64 {
	limit := podEphemeralLimit(pod)
	if ceiling := policy.Spec.PolicyThresholdBytes; ceiling != nil && *ceiling > 0 &&
		(limit <= 0 || *ceiling < limit) {
		return *ceiling
	}
	return limit
}

// podRisk holds ranking inputs for one matching Pod at one tick.
// It holds the latest reading and the estimate.
// It also holds the level from that estimate.
// Classify that level from Normal.
// A non-worst Pod has no phase history in v0.1.
type podRisk struct {
	pod       corev1.Pod
	usedBytes int64
	threshold int64
	// ratio gives usedBytes as a share of the Pod ephemeral-storage limit.
	// ratio is 0 when the Pod has no limit.
	ratio    float64
	estimate predict.Result
	// tte gives the ranking time-to-threshold in seconds.
	// tte is nil when the value is unknown.
	// Unknown cases include flat or falling usage.
	// They also include insufficient data, stale data, and no threshold.
	// A Pod at or over its threshold ranks with tte 0.
	// This rule applies even when the estimate reports no TTE.
	// Stale or thin data can cause that case.
	// The current reading already crosses the line.
	// A Pod at 95% or more of its threshold can also lack estimate TTE.
	// Such a Pod ranks with a synthetic 60s tte.
	// See selectWorst.
	// Use synthetic tte only for ranking.
	// Status publishes the estimate TTE.
	tte   *float64
	level predict.Level
}

// rankBefore reports if a ranks before b as worst Pod.
// Priority 1 is TTE, smallest first.
// Time left is the real danger.
// Percent full alone can pick a slow 90% Pod.
// A fast 70% Pod can hit the line first.
// Priority 2 is most storage.
// Compare the share of limit first.
// Then compare bytes.
// Then compare name.
// This order is deterministic for equal-TTE ties.
// No-TTE Pods rank after each TTE Pod.
// This order is also deterministic for no-TTE Pods.
func rankBefore(a, b podRisk) bool {
	if (a.tte == nil) != (b.tte == nil) {
		return a.tte != nil
	}
	if a.tte != nil && *a.tte != *b.tte {
		return *a.tte < *b.tte
	}
	if a.ratio != b.ratio {
		return a.ratio > b.ratio
	}
	if a.usedBytes != b.usedBytes {
		return a.usedBytes > b.usedBytes
	}
	return a.pod.Name < b.pod.Name
}

// selectWorst estimates each matching Pod.
// It picks the worst Pod with rankBefore.
// Stickiness applies during an active incident.
// See the stickiness comment below.
// Each matching Pod already has sample history.
// sample() appends samples by Pod UID.
// It does not append only for the previous worst Pod.
// Estimation is in-memory arithmetic on held data.
// It needs no extra polling.
// A Pod cannot win with a sample older than three poll intervals.
// A gone or replaced Pod must not hold status or actions.
// Status and actions must not point at a dead IP.
func (r *StorageCheckpointPolicyReconciler) selectWorst(policy *storagev1alpha1.StorageCheckpointPolicy, pods []corev1.Pod, interval time.Duration) (podRisk, bool) {
	now := time.Now()
	var ranked []podRisk
	for _, pod := range pods {
		latest, ok := r.samples.latest(pod.UID)
		if !ok || now.Sub(latest.Fetched) > 3*interval {
			continue
		}
		window := r.samples.window(pod.UID)
		samples := make([]predict.Sample, len(window))
		for i := range window {
			samples[i] = predict.Sample{Time: window[i].Time, UsedBytes: window[i].UsedBytes}
		}
		threshold := thresholdBytes(policy, pod)
		// A value is stale after one sensor refresh plus two polls without change.
		// Each fetch gives a fresh timestamp.
		// The value lags behind that timestamp.
		// Start the stale clock at the last value change.
		// Do not start it at the last fetch.
		// Cap projection age at one refresh.
		// Carry an unchanged value forward for one refresh at most.
		// Do not carry it forward without a limit.
		estimate := predict.Estimate(samples, threshold, now,
			time.Duration(sensorRefreshSeconds)*time.Second+2*interval,
			time.Duration(sensorRefreshSeconds)*time.Second)
		risk := podRisk{
			pod:       pod,
			usedBytes: latest.UsedBytes,
			threshold: threshold,
			estimate:  estimate,
			tte:       estimate.TimeToThresholdSeconds,
		}
		if limit := podEphemeralLimit(pod); limit > 0 {
			risk.ratio = float64(latest.UsedBytes) / float64(limit)
		}
		if threshold > 0 && estimate.ProjectedUsageBytes >= threshold {
			zero := 0.0
			risk.tte = &zero
		}
		// Guardrail: a Pod at 95% or more of its threshold can lack TTE.
		// Flat usage can cause that case.
		// Thin or stale data can also cause it.
		// One burst can take such a Pod to the line.
		// Ranking it behind a 500s countdown reacts too late.
		// Give it a synthetic ranking TTE of 60s.
		// It then ranks behind real countdowns of 60s or less.
		// It ranks ahead of larger countdowns and other no-TTE Pods.
		// Use the synthetic value only for ranking.
		// Status keeps the real estimate TTE, which is nil.
		// Classify the level from the real TTE.
		// The synthetic value never appears as a measurement.
		// It never makes the Pod Critical alone.
		if risk.tte == nil && threshold > 0 &&
			estimate.ProjectedUsageBytes >= int64(0.95*float64(threshold)) {
			synthetic := 60.0
			risk.tte = &synthetic
		}
		risk.level = predict.NextLevel(predict.LevelNormal, predict.Risk{
			UsageBytes:             estimate.ProjectedUsageBytes,
			ThresholdBytes:         threshold,
			TimeToThresholdSeconds: estimate.TimeToThresholdSeconds,
			Quality:                estimate.Quality,
		}, warningConfig.ForSize(threshold))
		ranked = append(ranked, risk)
	}
	if len(ranked) == 0 {
		return podRisk{}, false
	}

	best := ranked[0]
	for _, risk := range ranked[1:] {
		if rankBefore(risk, best) {
			best = risk
		}
	}

	// Stickiness: TTE is a noisy estimate.
	// Without stickiness, the worst Pod can change at each tick.
	// Two filling Pods can trade that rank.
	// Neither incident then finishes.
	// An incident is active in Warning or Critical phase.
	// A confirmed pause also makes an incident active.
	// The status Pod stays worst during that incident.
	// A Critical challenger can replace it with a much smaller TTE.
	// That TTE must be less than half the current Pod TTE.
	// A paused Pod usually loses its TTE.
	// The pause stops the fill.
	// A nil current TTE never yields during pause or checkpointing.
	// It yields only with no work in progress for the current Pod.
	// The challenger must also be Critical.
	status := policy.Status
	active := status.Phase == string(predict.LevelWarning) ||
		status.Phase == string(predict.LevelCritical) || status.Paused
	if !active || best.pod.Name == status.ObservedPod {
		return best, true
	}
	for _, risk := range ranked {
		if risk.pod.Name != status.ObservedPod {
			continue
		}
		// A replacement Pod can reuse the incident Pod name.
		// That Pod is not the incident Pod.
		// The pause confirmation uses UID scope.
		// Stickiness uses the same UID scope.
		if status.Paused && status.PausedPodUID != string(risk.pod.UID) {
			break
		}
		challengerWins := best.level == predict.LevelCritical && best.tte != nil &&
			((risk.tte != nil && *best.tte < *risk.tte/2) ||
				(risk.tte == nil && !status.Paused && status.CheckpointGeneration == 0))
		if !challengerWins {
			return risk, true
		}
		break
	}
	return best, true
}

// podEphemeralLimit returns the Pod ephemeral-storage budget.
// Add the app container limits.
// Find the largest single init container limit.
// Return the larger of those two values.
// Kubernetes runs init containers one at a time.
// A sum of init limits overstates the budget.
func podEphemeralLimit(pod corev1.Pod) int64 {
	var appTotal, maxInit int64
	for _, c := range pod.Spec.Containers {
		if limit, ok := c.Resources.Limits[corev1.ResourceEphemeralStorage]; ok {
			appTotal += limit.Value()
		}
	}
	for _, c := range pod.Spec.InitContainers {
		if limit, ok := c.Resources.Limits[corev1.ResourceEphemeralStorage]; ok {
			if v := limit.Value(); v > maxInit {
				maxInit = v
			}
		}
	}
	if maxInit > appTotal {
		return maxInit
	}
	return appTotal
}

func (r *StorageCheckpointPolicyReconciler) event(policy *storagev1alpha1.StorageCheckpointPolicy, eventType, reason, message string) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(policy, nil, eventType, reason, "Measure", "%s", message)
}

// policiesForPod maps a Pod change to matching Policies.
// A new or replaced Pod then needs no wait for the next poll.
//
// Get candidates from the field index on spec.selector.matchLabels.
// That index is policySelectorIndex.
// Do one index lookup for each Pod label.
// Also check the expressions-only bucket.
// A Policy cannot match with no matchLabels entry in common with the Pod.
// Do not list such a Policy.
// Check each candidate against its full selector.
// Enqueue a candidate only after that check.
// The index only narrows the candidate set.
// The index never decides a match.
// A lookup can fail when the index is not registered.
// Then enqueue nothing.
// The next poll picks up the Pod instead.
func (r *StorageCheckpointPolicyReconciler) policiesForPod(ctx context.Context, obj client.Object) []reconcile.Request {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}
	keys := make([]string, 0, len(pod.Labels)+1)
	keys = append(keys, policySelectorExpressionsOnly)
	for k, v := range pod.Labels {
		keys = append(keys, k+"="+v)
	}
	seen := make(map[types.NamespacedName]struct{})
	var requests []reconcile.Request
	for _, key := range keys {
		policies := &storagev1alpha1.StorageCheckpointPolicyList{}
		if err := r.List(ctx, policies, client.InNamespace(pod.Namespace), client.MatchingFields{policySelectorIndex: key}); err != nil {
			return nil
		}
		for i := range policies.Items {
			policy := &policies.Items[i]
			name := types.NamespacedName{Namespace: policy.Namespace, Name: policy.Name}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.Selector)
			// An empty selector matches each Pod.
			// Reconcile rejects an empty selector.
			// Do not enqueue it for each Pod event.
			if err != nil || selector.Empty() || !selector.Matches(labels.Set(pod.Labels)) {
				continue
			}
			requests = append(requests, reconcile.Request{NamespacedName: name})
		}
	}
	return requests
}

// policySelectorIndex is the field index for candidate Policies.
// policiesForPod uses it to avoid a namespace list at each Pod event.
// Index a Policy under one key for each matchLabels entry.
// Each key has the form "key=value".
// Index a Policy with matchExpressions and no matchLabels differently.
// Use policySelectorExpressionsOnly for that Policy.
// Index a Policy with an empty selector under no key.
// Such a Policy is never a candidate.
const policySelectorIndex = "spec.selector.matchLabels"

// policySelectorExpressionsOnly is the index key for one Policy type.
// That type has matchExpressions but no matchLabels.
// The key has no "=" character.
// Thus, it cannot collide with a "key=value" label key.
// Label keys and values cannot contain "=".
const policySelectorExpressionsOnly = "matchExpressions-only"

func policySelectorIndexKeys(obj client.Object) []string {
	policy, ok := obj.(*storagev1alpha1.StorageCheckpointPolicy)
	if !ok {
		return nil
	}
	selector := policy.Spec.Selector
	if len(selector.MatchLabels) > 0 {
		keys := make([]string, 0, len(selector.MatchLabels))
		for k, v := range selector.MatchLabels {
			keys = append(keys, k+"="+v)
		}
		return keys
	}
	if len(selector.MatchExpressions) > 0 {
		return []string{policySelectorExpressionsOnly}
	}
	return nil
}

func (r *StorageCheckpointPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Register the field index before the manager cache starts.
	// Pod events can then look up Policies by selector.
	// They do not need a namespace list.
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &storagev1alpha1.StorageCheckpointPolicy{}, policySelectorIndex, policySelectorIndexKeys); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&storagev1alpha1.StorageCheckpointPolicy{}).
		Named("storagecheckpointpolicy").
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.policiesForPod)).
		Complete(r)
}
