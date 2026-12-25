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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// JSON tags are required. Give each new field a JSON tag for serialization.

// StorageCheckpointPolicySpec defines the desired state of StorageCheckpointPolicy.
type StorageCheckpointPolicySpec struct {
	// Selector is the label selector for the Pods this Policy protects.
	// This field is required.
	Selector metav1.LabelSelector `json:"selector"`

	// PollInterval sets the kubelet Summary API poll interval.
	// The default value is "10s". Use "11s" to drift against the kubelet
	// 10s housekeeping cycle. This interval applies to selected Pods only.
	// +optional
	// +kubebuilder:default="10s"
	PollInterval string `json:"pollInterval,omitempty"`

	// Storage sets the S3-compatible checkpoint target.
	Storage StorageRef `json:"storage"`

	// AppEndpoint sets the port and base path for the application contract
	// in the Pod.
	AppEndpoint AppEndpoint `json:"appEndpoint"`

	// PolicyThresholdBytes sets an optional hard ceiling below the Pod limit.
	// The value is in bytes. Use it only as a trigger aid. TTE drives the action.
	// +optional
	PolicyThresholdBytes *int64 `json:"policyThresholdBytes,omitempty"`

	// CleanupRoots lists the roots from which the app can offer cleanup
	// candidates. The controller never widens this list.
	// +optional
	CleanupRoots []string `json:"cleanupRoots,omitempty"`
}

// StorageRef identifies the S3-compatible checkpoint backend.
// It also identifies the Secret with the backend credentials.
type StorageRef struct {
	Bucket            string `json:"bucket"`
	Endpoint          string `json:"endpoint"`
	CredentialsSecret string `json:"credentialsSecret"`
}

// AppEndpoint identifies the application MAYDAY contract listener.
type AppEndpoint struct {
	Port     int32  `json:"port"`
	BasePath string `json:"basePath,omitempty"`
}

// StorageCheckpointPolicyStatus defines the observed state of StorageCheckpointPolicy.
type StorageCheckpointPolicyStatus struct {
	// Phase shows the current workflow state: Normal|Notice|Warning|Critical|Recovery.
	// +optional
	// +kubebuilder:validation:Enum=Normal;Notice;Warning;Critical;Recovery
	Phase string `json:"phase,omitempty"`

	// Paused is true after the app confirms a pause. Paused is false after
	// the app confirms a resume. This field durably records the last
	// confirmed pause state. A failed pause leaves Paused false. The next
	// reconcile then retries the pause. The controller does not assume that
	// the app is paused.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// PausedPodUID identifies the Pod for the pause confirmation.
	// The controller confirms a pause for each Pod. A replacement Pod with
	// the same name does not count as paused.
	// +optional
	PausedPodUID string `json:"pausedPodUID,omitempty"`

	// RecoveryStartedAt records the start time of Recovery after verified
	// reclamation.
	// +optional
	RecoveryStartedAt *metav1.Time `json:"recoveryStartedAt,omitempty"`

	// ObservedPod identifies the selected Pod for this status.
	// The controller selects the worst Pod. It ranks the smallest
	// time-to-threshold first. It then ranks the most storage. Events and
	// logs hold the per-Pod detail.
	// +optional
	ObservedPod string `json:"observedPod,omitempty"`

	// ObservedUsageBytes records the last measured ephemeral-storage usage
	// of ObservedPod.
	// +optional
	ObservedUsageBytes int64 `json:"observedUsageBytes,omitempty"`

	// VelocityBytesPerSec records the measured growth velocity.
	// +optional
	VelocityBytesPerSec float64 `json:"velocityBytesPerSec,omitempty"`

	// TimeToEvictionSeconds is nil when the value is unknown.
	// Never store a fake number in this field.
	// +optional
	TimeToEvictionSeconds *float64 `json:"tteSeconds,omitempty"`

	// EstimateQuality shows the estimate quality: ok|insufficient|stale.
	// +optional
	// +kubebuilder:validation:Enum=ok;insufficient;stale
	EstimateQuality string `json:"estimateQuality,omitempty"`

	// SampleCount records the number of samples in the estimate window.
	// +optional
	SampleCount int `json:"sampleCount,omitempty"`

	// MeasurementTime records the kubelet timestamp of the newest sample.
	// Subtract this value from now to get the sample age.
	// +optional
	MeasurementTime *metav1.Time `json:"measurementTime,omitempty"`

	// WindowSeconds records the time between the oldest and newest samples.
	// The estimate uses these samples.
	// +optional
	WindowSeconds float64 `json:"windowSeconds,omitempty"`

	// LastCheckpointGeneration records the last verified checkpoint generation.
	// +optional
	LastCheckpointGeneration int64 `json:"lastCheckpointGeneration,omitempty"`

	// CheckpointGeneration records the generation under creation or
	// verification. The value is 0 until the first Critical phase.
	// +optional
	CheckpointGeneration int64 `json:"checkpointGeneration,omitempty"`

	// CheckpointState records the app checkpoint state, or verified/failed.
	// +optional
	CheckpointState string `json:"checkpointState,omitempty"`

	// CheckpointLevel records the highest proven verification level.
	// The levels are none, transport, metadata, checksum, readback, and
	// restore. See Section 9.2.
	// +optional
	CheckpointLevel string `json:"checkpointLevel,omitempty"`

	// CheckpointSizeBytes records the checkpoint size that the app reported.
	// +optional
	CheckpointSizeBytes int64 `json:"checkpointSizeBytes,omitempty"`

	// CheckpointAttempts counts failed attempts for the current generation.
	// +optional
	CheckpointAttempts int `json:"checkpointAttempts,omitempty"`

	// CheckpointError records the last failure reason.
	// The value is empty after success.
	// +optional
	CheckpointError string `json:"checkpointError,omitempty"`

	// LastCleanupGeneration records the last generation that finished cleanup.
	// +optional
	LastCleanupGeneration int64 `json:"lastCleanupGeneration,omitempty"`

	// CleanupState records pending|done|failed for the current generation.
	// +optional
	CleanupState string `json:"cleanupState,omitempty"`

	// CleanupAttempts counts failed cleanup attempts for the current generation.
	// +optional
	CleanupAttempts int `json:"cleanupAttempts,omitempty"`

	// CleanupError records the last cleanup failure.
	// The value is empty after success.
	// +optional
	CleanupError string `json:"cleanupError,omitempty"`

	// CleanupUsageBeforeBytes records the measured usage immediately before
	// cleanup. Use the same accounting source to verify reclaimed bytes.
	// +optional
	CleanupUsageBeforeBytes int64 `json:"cleanupUsageBeforeBytes,omitempty"`

	// CleanupMeasured is true when the Summary API supplies the reclaimed
	// bytes. An app filesystem estimate does not make it true.
	// +optional
	CleanupMeasured bool `json:"cleanupMeasured,omitempty"`

	// LastCleanupReport records the last reclamation report.
	// +optional
	LastCleanupReport *CleanupReport `json:"lastCleanupReport,omitempty"`

	// Conditions show the current state of the StorageCheckpointPolicy resource.
	// Each condition has a unique type. Each condition shows the status of
	// one resource aspect.
	//
	// Standard condition types include:
	// - "Available": the resource is fully functional
	// - "Progressing": the resource is in creation or update
	// - "Degraded": the resource failed to reach its desired state.
	//   The resource can also fail to maintain its desired state.
	//
	// Each condition status is True, False, or Unknown.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// CleanupReport holds the four reclamation numbers separately.
// See Section 10.6.
type CleanupReport struct {
	CandidateBytes int64 `json:"candidateBytes,omitempty"`
	UnlinkedBytes  int64 `json:"unlinkedBytes,omitempty"`
	HeldOpenBytes  int64 `json:"heldOpenBytes,omitempty"`
	ReclaimedBytes int64 `json:"reclaimedBytes,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// StorageCheckpointPolicy is the schema for the storagecheckpointpolicies API.
type StorageCheckpointPolicy struct {
	metav1.TypeMeta `json:",inline"`

	// metadata holds the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of StorageCheckpointPolicy.
	// +required
	Spec StorageCheckpointPolicySpec `json:"spec"`

	// status defines the observed state of StorageCheckpointPolicy.
	// +optional
	Status StorageCheckpointPolicyStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// StorageCheckpointPolicyList contains a list of StorageCheckpointPolicy items.
type StorageCheckpointPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []StorageCheckpointPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &StorageCheckpointPolicy{}, &StorageCheckpointPolicyList{})
		return nil
	})
}
