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
	// maxCheckpointAttempts stops a failing backend from being retried forever
	// (Section 15: retry with a cap and a log).
	maxCheckpointAttempts = 3
	// cleanupLeaseDuration is how long the application may execute one cleanup.
	// It must exceed the tombstone grace period plus the delete pass.
	cleanupLeaseDuration = 2 * time.Minute
)

const (
	defaultPollInterval = 10 * time.Second
	// pauseRetryInterval is the requeue delay after a failed pause or
	// resume call. Warning starts with about 47s of TTE on a 1GiB Pod
	// and saving needs about 37s, so retrying after a whole poll
	// interval (11s) would eat the decision margin; 2s retries fast
	// without hammering a struggling app in a tight loop.
	pauseRetryInterval = 2 * time.Second
	// historyRetention is how long a Pod's series survives without a sample.
	historyRetention = 5 * time.Minute
	// estimateInsufficient is the honest quality when no estimate can be made.
	estimateInsufficient = predict.QualityInsufficient
	// recoverySettle is how long Recovery waits after reclamation before it
	// returns to Normal, covering the app's own resume ramp.
	//
	// shortcut: the contract has no ramp-complete signal, so this is a fixed
	// window rather than the app's actual ramp length (Section 8.4).
	recoverySettle = 30 * time.Second
)

// sensorRefreshSeconds is how often the kubelet's ephemeral-storage VALUE
// changes: about 90s on k3d (measured, see docs/BUILD-NOTES.md). The
// fs-stats timestamp advances on every fetch, so a reading is never 90s
// old by its timestamp — what lags is usedBytes, which holds constant for
// ~80-160s and then steps. A value younger than one refresh cycle is
// current for this sensor, not stale. Re-measure the usedBytes step
// interval if the cluster changes; this is a measured value, not a law of
// Kubernetes.
const sensorRefreshSeconds = 90

// warningConfig is the warning budget. Upload is measured: Benchmark 2
// (docs/BUILD-NOTES.md) puts checkpoint create+upload+read-back at about
// 8.9 ms/MiB, so the controller sizes Upload per reconcile from the
// threshold (WarningConfig.ForSize) instead of a fixed guess. Pause and
// Cleanup are measured too (step 7 timing runs): the slowest of three
// Warning runs was 0.87ms pause and 2.06s cleanup, budgeted at 1ms and 3s.
// Checkpoint, Verify, Buffer and the decision margin remain estimates.
//
// Cleanup stays 3s (decision, 10 Dec 2026; see docs/BUILD-NOTES.md). An
// earlier proposal raised it to 8s for a node-wide API stall, but no 8s
// cleanup was ever measured: the stall run's cleanup took 0.66ms (replay
// cache) and the stall itself was the manager losing leader election and
// exiting — an API-layer event that could have hit any phase, not a
// cleanup duration. Stall risk lives in Buffer (10s) plus the decision
// margin (10s), not in Cleanup. Cleanup is a planning number only: it
// sizes the bands through Required.Total; the cleanup call itself is
// bounded by the 90s cleanupTimeout in internal/appclient with replay.
var warningConfig = predict.WarningConfig{
	Required: predict.Required{
		Pause:      time.Millisecond,
		Checkpoint: 10 * time.Second,
		// Upload is set per reconcile by ForSize; zero here means unset.
		Upload:  0,
		Verify:  5 * time.Second,
		Cleanup: 3 * time.Second,
		Buffer:  10 * time.Second,
	},
	DecisionMargin: 10 * time.Second,
}

// State strings stored in Policy status. A typo here would invent a new
// state, so they live in one place.
const (
	stateVerified = "verified"
	stateFailed   = "failed"
	stateDone     = "done"
)

// EventRecorder is the one method MAYDAY uses from the controller-runtime
// recorder, so tests need a four-line stub instead of the full interface.
type EventRecorder interface {
	Eventf(regarding runtime.Object, related runtime.Object, eventtype, reason, action, note string, args ...any)
}

// App is the Section 11 application contract. Nil disables pause/resume and
// checkpointing.
type App interface {
	Pause(ctx context.Context, ep appclient.Endpoint, incidentID string) error
	Resume(ctx context.Context, ep appclient.Endpoint, incidentID string) error
	Checkpoint(ctx context.Context, ep appclient.Endpoint, req appclient.CheckpointRequest) (appclient.CheckpointStatus, error)
	CleanupCandidates(ctx context.Context, ep appclient.Endpoint, generation int64) (appclient.CleanupManifest, error)
	Cleanup(ctx context.Context, ep appclient.Endpoint, req appclient.CleanupRequest) (appclient.CleanupResult, error)
}

// StorageCheckpointPolicyReconciler reconciles a StorageCheckpointPolicy object
type StorageCheckpointPolicyReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// Usage reads ephemeral-storage usage. Nil disables sampling (tests only).
	Usage measure.Provider
	// Recorder emits Kubernetes events. Nil is tolerated.
	Recorder EventRecorder
	// App calls the application contract. Nil disables pause/resume (tests only).
	App App

	samples sampleStore
}

// +kubebuilder:rbac:groups=storage.mayday.dev,resources=storagecheckpointpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.mayday.dev,resources=storagecheckpointpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes/proxy,verbs=get
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile samples the Policy's Pods, publishes the worst one to status, and
// acts on phase changes: pause, then a verified checkpoint at Critical, then
// cleanup of the verified generation before any resume.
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

	// Watch-fed cache read, never an API list per tick.
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(policy.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return ctrl.Result{}, err
	}

	measurementFailed := r.sample(ctx, policy, pods.Items, interval)
	// Prune here, not in sample: sample returns early when Usage is nil,
	// and dead Pod series must not leak even on that path.
	r.samples.prune(time.Now().Add(-historyRetention))
	pauseRetry := r.publishWorst(ctx, policy, pods.Items, interval)

	// A dead node gets hammered at full poll rate otherwise; back off to
	// three intervals so the warning events and the API load stay bounded.
	// A failed pause/resume overrides the backoff: the app call is known
	// to be needed now, and every poll interval of delay comes straight
	// out of the decision margin.
	requeue := interval
	if measurementFailed {
		requeue = 3 * interval
	}
	if pauseRetry && pauseRetryInterval < requeue {
		requeue = pauseRetryInterval
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// sample polls the Summary API once per node that has at least one Pod due,
// then appends one sample per Pod. Node-level cost, not Pod-level. It
// reports whether any node's read failed, so Reconcile can back off.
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

// publishWorst writes the worst selected Pod and its least-squares estimate to
// status. A write happens only when a new sample arrived, the level changed,
// the worst Pod changed, or a pause/resume was confirmed: the projected TTE
// moves with the wall clock on every reconcile, so writing on any estimate
// change turns one write into a reconcile loop (the write triggers a watch
// event, which reconciles again, which writes again — 59 writes in one
// second on the laptop cluster). The level still decides on the projected
// TTE every tick, so a projection-driven level change between polls is
// still written. Checkpoint/cleanup progress does not open the gate: it is
// re-derived on the next poll tick, when a new sample opens the gate, and a
// failing checkpoint increments its attempt count on every tick, which
// would reintroduce the loop. Pause/resume confirmation does open it:
// act() only calls the app when wantPaused flips, so once the confirmation
// is persisted the next tick sees confirmed == wantPaused and makes no
// call, which cannot loop. Without it, a pause that succeeds on a
// no-sample tick is discarded and re-issued on the next poll, and a
// duplicate resume restarts the app's ramp.
// publishWorst reports whether a pause/resume call failed and should be
// retried after pauseRetryInterval instead of the poll interval.
func (r *StorageCheckpointPolicyReconciler) publishWorst(ctx context.Context, policy *storagev1alpha1.StorageCheckpointPolicy, pods []corev1.Pod, interval time.Duration) bool {
	log := logf.FromContext(ctx)
	now := time.Now()

	pick, found := r.selectWorst(policy, pods, interval)
	worst, usedBytes := pick.pod, pick.usedBytes
	status := policy.Status.DeepCopy()

	// No Pod selected: the incident ends with the Pod. Clearing the status
	// is itself the write; once cleared, the next reconcile finds nothing
	// to clear and stops.
	retrySoon := false
	if !found {
		if !clearStaleStatus(status) {
			return false
		}
	} else {
		window := r.samples.window(worst.UID)
		// (a) A new sample arrived for the worst Pod: the newest sample's
		// kubelet time differs from the published MeasurementTime. The
		// timestamp is fresh on every fetch, so this fires on every poll
		// and never on a watch-triggered extra reconcile.
		newSample := status.MeasurementTime == nil ||
			!window[len(window)-1].Time.Equal(status.MeasurementTime.Time)
		// (c) The worst Pod changed.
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
		// selectWorst already estimated every matching Pod with the
		// stale/projection rules documented there; reuse its estimate
		// for the picked Pod instead of estimating twice.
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

		// Checkpoint/cleanup progress is tracked so pause, checkpoint,
		// and cleanup can see their own mutations, but it does not open
		// the write gate: it is re-derived on the next poll tick, when a
		// new sample opens the gate.
		actionChanged := false
		verifyReclamation(status, &actionChanged)

		// shortcut: only the Pod-limit risk path is wired; node pressure needs
		// verified kubelet thresholds (Sections 5.2 and 14.4).
		oldLevel := predict.Level(status.Phase)
		if oldLevel == "" {
			oldLevel = predict.LevelNormal
		}
		nextLevel := predict.NextLevel(oldLevel, predict.Risk{
			// The level decides on the projected usage, not the last
			// reading: the reading's value can be ~90s old (the timestamp
			// is fresh, the value lags), and the projected value is where
			// the Pod is now. status.ObservedUsageBytes above keeps the
			// reading itself; the projection is a decision input, not a
			// measurement.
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
		// (b) The level changed. The projected TTE moves between polls,
		// so this is what carries a projection-driven escalation to
		// status when no new sample arrived.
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
		// Pause/resume runs every tick, not just on transitions: a failed
		// call retries after pauseRetryInterval until the app confirms.
		// Its confirmation opens the write gate (see the doc comment
		// above); checkpoint/cleanup progress does not.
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

// clearStaleStatus resets a Policy's status when no Pod is selected, so a
// gone Pod cannot keep status and actions pointed at it, and a replacement
// Pod starts a fresh incident instead of the old one's checkpoint, cleanup
// or pause state. It reports whether anything changed.
func clearStaleStatus(status *storagev1alpha1.StorageCheckpointPolicyStatus) bool {
	changed := false
	// The selected Pods are gone or have no sample: stale estimates must not
	// keep looking healthy, and the incident ends with the Pod.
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

// manageCheckpoint starts or polls the Section 9 checkpoint once the Pod is at
// Warning or worse. Pause runs first at the same transition, then the app
// quiesces and checkpoints. Checkpoint bytes never pass through the controller:
// this carries the instruction and reads back a manifest, which Section 9.2
// then verifies before anything downstream may rely on it.
func (r *StorageCheckpointPolicyReconciler) manageCheckpoint(ctx context.Context, policy *storagev1alpha1.StorageCheckpointPolicy, status *storagev1alpha1.StorageCheckpointPolicyStatus, pod corev1.Pod, level predict.Level, changed *bool) {
	if r.App == nil || (level != predict.LevelWarning && level != predict.LevelCritical) ||
		policy.Spec.AppEndpoint.Port == 0 || pod.Status.PodIP == "" {
		return
	}
	// A verified generation may still need its cleanup retried. Without this,
	// cleanup would run only on the reconcile that verified the checkpoint and
	// a transient failure could never reach the attempt cap.
	if status.CheckpointState == stateVerified && status.LastCheckpointGeneration >= status.CheckpointGeneration {
		if gen := status.LastCheckpointGeneration; status.LastCleanupGeneration < gen {
			status.CleanupUsageBeforeBytes = status.ObservedUsageBytes
			status.CleanupMeasured = false
			r.manageCleanup(ctx, policy, status, pod, gen, changed)
		}
		return
	}
	// A failing backend gets a capped number of attempts, then stays paused
	// with the failure visible in status (Section 15).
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

		// Cleanup runs once per verified generation, before any resume.
		if status.LastCleanupGeneration < gen {
			status.CleanupUsageBeforeBytes = status.ObservedUsageBytes
			status.CleanupMeasured = false
			r.manageCleanup(ctx, policy, status, pod, gen, changed)
		}
	}
}

// manageCleanup asks the application for its candidate manifest, sends only the
// approved candidates back under a fencing lease, and records the four-number
// reclamation report (Section 10).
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
		// The executor enforces the same rules; a path that is not local is
		// never sent, so a bad manifest cannot widen the blast radius.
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
		// The manifest's base directory lets the controller check root
		// membership itself, so an app that offers candidates outside
		// the roots without enforcing them cannot get them approved.
		// A manifest without an absolute base directory keeps the old
		// behaviour: the roots ride along and the app enforces them.
		if len(policy.Spec.CleanupRoots) > 0 && filepath.IsAbs(manifest.BaseDir) &&
			!appclient.CandidateUnderRoots(policy.Spec.CleanupRoots, manifest.BaseDir, c.Path) {
			r.event(policy, corev1.EventTypeWarning, "CleanupCandidateRejected",
				fmt.Sprintf("generation %d: candidate %q resolves outside the cleanup roots", gen, c.Path))
			continue
		}
		approved = append(approved, c)
	}

	// The lease ID is stable per Policy and generation: a retried request after
	// a timeout must discover that the first call already succeeded (Section 11).
	lease := appclient.CleanupLease{
		ID:         fmt.Sprintf("%s/%d", policy.UID, gen),
		ExpiresAt:  time.Now().Add(cleanupLeaseDuration).UTC(),
		Generation: gen,
	}
	result, err := r.App.Cleanup(ctx, ep, appclient.CleanupRequest{
		IncidentID: fmt.Sprintf("%s/cleanup/%d", policy.UID, gen),
		Lease:      lease,
		Candidates: approved,
		// The roots ride along for the app to enforce at execution time
		// too: the controller already refused out-of-roots candidates
		// when the manifest reported a base directory, and the app
		// re-checks against its own directory before tombstoning.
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

// verifyReclamation replaces the app's filesystem estimate with the drop the
// Summary API reports, the headline number in Section 10.6.
//
// shortcut: the drop is attributed to the last cleanup while the same Pod is
// observed; multi-Pod attribution waits for per-Pod cleanup state.
func verifyReclamation(status *storagev1alpha1.StorageCheckpointPolicyStatus, changed *bool) {
	if status.CleanupState != stateDone || status.CleanupMeasured || status.LastCleanupReport == nil || status.CleanupUsageBeforeBytes <= 0 {
		return
	}
	after := status.ObservedUsageBytes
	if after >= status.CleanupUsageBeforeBytes {
		// No drop observed. When the app reported zero reclaimed bytes
		// there is no drop to wait for: the files are already unlinked
		// (or there was nothing to delete), so waiting would hold the Pod
		// paused forever — Recovery and the next generation both need
		// CleanupMeasured. Accept the app's zero and mark it measured.
		// When the app reported more than zero, the Summary sample is
		// just stale (it steps ~90s) and the drop is still coming.
		if status.LastCleanupReport.ReclaimedBytes == 0 {
			status.CleanupMeasured = true
			*changed = true
		}
		return
	}
	// The Summary API is the headline number; the app's unlinked bytes are
	// kept separately because accounting can disagree with the filesystem.
	status.LastCleanupReport.ReclaimedBytes = status.CleanupUsageBeforeBytes - after
	status.CleanupMeasured = true
	*changed = true
}

// act drives the app's pause state toward what the current level needs.
// Pause starts at Warning; once paused it holds through Notice. Recovery
// resumes the app so its own ramp can run, and a new risk pauses it again
// (Section 8.4).
//
// act runs on every reconcile, not just on phase transitions. status.Paused
// and status.PausedPodUID are the durable record of the last confirmed
// pause, scoped to the Pod that confirmed it, so a failed call is retried
// instead of being forgotten until the next transition. act reports
// whether the call failed, so Reconcile can retry after
// pauseRetryInterval rather than a whole poll interval.
//
// shortcut: only the worst Pod is acted on, and only it is resumed. The
// worst Pod is picked TTE-first (see rankBefore) with stickiness during an
// active incident, so a paused Pod normally stays worst until its incident
// finishes; if a Critical challenger with a much smaller TTE does take
// over, the paused Pod keeps its pause until it is the worst Pod again.
// Per-Pod action tracking needs per-Pod status, which v0.1 does not have.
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

// beginNewGeneration rotates the checkpoint generation when a new crisis
// arrives after a completed reclamation. The previous generation is verified
// and its files are gone, so reusing it would skip both checkpoint and cleanup.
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

// holdIncompleteIntervention keeps a paused workload paused on a flat reading
// until its checkpoint is verified and cleaned up (Section 7). A lull during a
// long checkpoint is not recovery; resuming there would restart the fill and
// certify a checkpoint the app no longer confirms.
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

// applyRecovery layers the Section 7 Recovery state on the prediction. Recovery
// is the resume ramp, not a risk level: it begins after reclamation is measured
// and the risk has cleared, and ends after the settle window so the app has
// time to ramp back on its own.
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

// thresholdBytes is the lower of the Pod's own limit and the Policy ceiling.
func thresholdBytes(policy *storagev1alpha1.StorageCheckpointPolicy, pod corev1.Pod) int64 {
	limit := podEphemeralLimit(pod)
	if ceiling := policy.Spec.PolicyThresholdBytes; ceiling != nil && *ceiling > 0 &&
		(limit <= 0 || *ceiling < limit) {
		return *ceiling
	}
	return limit
}

// podRisk is one matching Pod's ranking inputs for one tick: its latest
// reading, its estimate, and the level that estimate classifies to from
// Normal (a non-worst Pod has no phase history of its own in v0.1).
type podRisk struct {
	pod       corev1.Pod
	usedBytes int64
	threshold int64
	// ratio is usedBytes as a share of the Pod's ephemeral-storage limit,
	// 0 when no limit is set.
	ratio    float64
	estimate predict.Result
	// tte is the ranking time-to-threshold in seconds, nil when unknown
	// (flat or falling usage, insufficient or stale data, no threshold).
	// A Pod already at or over its threshold ranks with tte 0 even when
	// the estimate itself reports no TTE (stale or thin data): the line
	// is crossed on the reading we have. A Pod at 95% or more of its
	// threshold with no estimate TTE ranks with a synthetic 60s (see
	// selectWorst). Ranking only: status publishes the estimate's TTE.
	tte   *float64
	level predict.Level
}

// rankBefore reports whether a outranks b as the worst Pod. Priority 1 is
// TTE, smallest first: time left is the real danger, percent full alone
// picks a slow 90% Pod over a fast 70% Pod that hits the line first.
// Priority 2 is most storage: highest share of limit, then more bytes,
// then name, so equal-TTE ties and the no-TTE Pods (which rank after every
// TTE Pod) still order deterministically.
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

// selectWorst estimates every matching Pod and picks the worst by
// rankBefore, with stickiness during an active incident (below). Sample
// history already exists for every matching Pod — sample() appends per Pod
// UID, not only for the previous worst — so estimating all of them is
// in-memory arithmetic on data already held, no extra polling. A Pod whose
// newest sample is older than three poll intervals cannot win: a gone or
// replaced Pod must not keep status and actions pointed at a dead IP.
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
		// A value is stale only when it has not changed for longer than
		// one sensor refresh plus two polls. The timestamp is fresh on
		// every fetch; what lags is the value, so the stale clock runs
		// from the last value change, not the last fetch. The projection
		// age caps at one refresh: a value that has sat unchanged for
		// longer is carried forward at most one refresh, not indefinitely.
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
		// Guardrail: a Pod at 95% or more of its threshold with no TTE
		// (flat right now, or data too thin/stale to estimate) is one
		// burst away from the line, so ranking it behind a Pod with a
		// 500s countdown reacts late. Give it a synthetic ranking TTE
		// of 60s: behind real countdowns of 60s or less, ahead of larger
		// ones and other no-TTE Pods. Ranking only — status keeps the
		// estimate's real (nil) TTE, and the level below is classified
		// from the real TTE, so the synthetic value never shows as a
		// measurement and never makes the Pod Critical by itself.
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

	// Stickiness: TTE is a noisy estimate, so without this the worst Pod
	// can flap tick to tick between two filling Pods and neither incident
	// gets finished. While an incident is active for the status Pod
	// (Warning/Critical phase, or a confirmed pause), it stays worst
	// unless the challenger is Critical with a much smaller TTE: less
	// than half the current Pod's TTE. A paused Pod's own TTE usually
	// vanishes (the pause stops the fill), so a nil current TTE never
	// yields while paused or checkpointing; it yields only when nothing
	// is in progress for the current Pod and the challenger is Critical.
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
		// A replacement Pod reusing the name is not the incident Pod:
		// the pause confirmation is scoped by UID, so stickiness is too.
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

// podEphemeralLimit is the Pod's effective ephemeral-storage budget: the
// larger of the app containers' summed limits and the single largest init
// container limit. Kubernetes runs init containers one at a time, so
// summing them overstates the budget.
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

// policiesForPod maps a Pod change to the Policies that select it, so a new or
// replaced Pod is picked up without waiting for the next poll.
//
// The candidates come from the field index on spec.selector.matchLabels
// (policySelectorIndex): one index lookup per Pod label, plus the
// expressions-only bucket. A Policy whose matchLabels share no entry with
// the Pod cannot match it, so it is never listed. Every candidate is still
// verified against its full selector before it is enqueued — the index only
// narrows the set, it never decides a match. If a lookup fails (the index
// is not registered), nothing is enqueued and the Pod is picked up on the
// next poll instead.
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
			// An empty selector matches every Pod; Reconcile rejects it, so do
			// not enqueue it on every Pod event either.
			if err != nil || selector.Empty() || !selector.Matches(labels.Set(pod.Labels)) {
				continue
			}
			requests = append(requests, reconcile.Request{NamespacedName: name})
		}
	}
	return requests
}

// policySelectorIndex is the field index that lets policiesForPod find
// candidate Policies without listing the whole namespace per Pod event.
// A Policy is indexed under one key per matchLabels entry ("key=value"); a
// Policy with no matchLabels but with matchExpressions is indexed under
// policySelectorExpressionsOnly, and a Policy with an empty selector is
// indexed under nothing, so it is never a candidate.
const policySelectorIndex = "spec.selector.matchLabels"

// policySelectorExpressionsOnly is the index key for Policies whose
// selector has matchExpressions but no matchLabels. It carries no "=",
// so it can never collide with a "key=value" label key: label keys and
// values cannot contain "=".
const policySelectorExpressionsOnly = "matchExpressions-only"

// policySelectorIndexKeys returns the index keys for one Policy.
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

// SetupWithManager sets up the controller with the Manager.
func (r *StorageCheckpointPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// The field index must be registered before the manager's cache
	// starts, so Pod events can look Policies up by selector instead of
	// listing the namespace.
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &storagev1alpha1.StorageCheckpointPolicy{}, policySelectorIndex, policySelectorIndexKeys); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&storagev1alpha1.StorageCheckpointPolicy{}).
		Named("storagecheckpointpolicy").
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.policiesForPod)).
		Complete(r)
}
