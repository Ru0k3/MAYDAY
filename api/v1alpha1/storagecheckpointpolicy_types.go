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

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// StorageCheckpointPolicySpec defines the desired state of StorageCheckpointPolicy
type StorageCheckpointPolicySpec struct {
	// Label selector for the Pods this Policy protects. Required.
	Selector metav1.LabelSelector `json:"selector"`

	// PollInterval is the kubelet Summary API poll interval. Default "10s";
	// use "11s" to drift against kubelet's 10s housekeeping. Selected Pods only.
	// +optional
	// +kubebuilder:default="10s"
	PollInterval string `json:"pollInterval,omitempty"`

	// Storage is the S3-compatible checkpoint target.
	Storage StorageRef `json:"storage"`

	// AppEndpoint is the application contract base port/path inside the Pod.
	AppEndpoint AppEndpoint `json:"appEndpoint"`

	// PolicyThresholdBytes is an optional hard ceiling below the Pod limit, in
	// bytes. A trigger aid only - TTE drives action.
	// +optional
	PolicyThresholdBytes *int64 `json:"policyThresholdBytes,omitempty"`

	// CleanupRoots are the roots the app may offer cleanup candidates from.
	// The controller never widens this list.
	// +optional
	CleanupRoots []string `json:"cleanupRoots,omitempty"`
}

// StorageRef points at the S3-compatible checkpoint backend and the Secret
// holding its credentials.
type StorageRef struct {
	Bucket            string `json:"bucket"`
	Endpoint          string `json:"endpoint"`
	CredentialsSecret string `json:"credentialsSecret"`
}

// AppEndpoint is the application's MAYDAY contract listener.
type AppEndpoint struct {
	Port     int32  `json:"port"`
	BasePath string `json:"basePath,omitempty"`
}

// StorageCheckpointPolicyStatus defines the observed state of StorageCheckpointPolicy.
type StorageCheckpointPolicyStatus struct {
	// Phase is the current workflow state: Normal|Notice|Warning|Critical|Recovery.
	// +optional
	// +kubebuilder:validation:Enum=Normal;Notice;Warning;Critical;Recovery
	Phase string `json:"phase,omitempty"`

	// Paused is true once the app confirmed a pause, false once it confirmed
	// a resume. It is the durable record of the last confirmed pause state:
	// a failed pause leaves it false, so the next reconcile retries instead
	// of assuming the app is paused.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// PausedPodUID is the Pod the pause confirmation belongs to. A pause is
	// confirmed per Pod: a replacement Pod with the same name is not treated
	// as paused.
	// +optional
	PausedPodUID string `json:"pausedPodUID,omitempty"`

	// RecoveryStartedAt is when Recovery began after verified reclamation.
	// +optional
	RecoveryStartedAt *metav1.Time `json:"recoveryStartedAt,omitempty"`

	// ObservedPod is the selected Pod this status describes: the worst Pod
	// (highest share of its limit, bytes when no limit is set). Per-Pod detail
	// stays in events and logs.
	// +optional
	ObservedPod string `json:"observedPod,omitempty"`

	// ObservedUsageBytes is the last measured ephemeral-storage usage of
	// ObservedPod.
	// +optional
	ObservedUsageBytes int64 `json:"observedUsageBytes,omitempty"`

	// VelocityBytesPerSec is the measured growth velocity.
	// +optional
	VelocityBytesPerSec float64 `json:"velocityBytesPerSec,omitempty"`

	// TimeToEvictionSeconds is nil when unknown; never carry a fake number.
	// +optional
	TimeToEvictionSeconds *float64 `json:"tteSeconds,omitempty"`

	// EstimateQuality classifies the estimate: ok|insufficient|stale.
	// +optional
	// +kubebuilder:validation:Enum=ok;insufficient;stale
	EstimateQuality string `json:"estimateQuality,omitempty"`

	// SampleCount is the number of samples in the estimate's window.
	// +optional
	SampleCount int `json:"sampleCount,omitempty"`

	// MeasurementTime is the kubelet timestamp of the newest sample; its age is
	// now minus this value.
	// +optional
	MeasurementTime *metav1.Time `json:"measurementTime,omitempty"`

	// WindowSeconds is the time from the oldest to the newest sample used by
	// the estimate.
	// +optional
	WindowSeconds float64 `json:"windowSeconds,omitempty"`

	// LastCheckpointGeneration is the last verified checkpoint generation.
	// +optional
	LastCheckpointGeneration int64 `json:"lastCheckpointGeneration,omitempty"`

	// CheckpointGeneration is the generation currently being created or
	// verified. It is 0 until the first Critical phase.
	// +optional
	CheckpointGeneration int64 `json:"checkpointGeneration,omitempty"`

	// CheckpointState is the app's checkpoint state, or verified/failed.
	// +optional
	CheckpointState string `json:"checkpointState,omitempty"`

	// CheckpointLevel is the highest verification level proven: none,
	// transport, metadata, checksum, readback or restore (Section 9.2).
	// +optional
	CheckpointLevel string `json:"checkpointLevel,omitempty"`

	// CheckpointSizeBytes is the size the app reported for the checkpoint.
	// +optional
	CheckpointSizeBytes int64 `json:"checkpointSizeBytes,omitempty"`

	// CheckpointAttempts counts failed attempts for the current generation.
	// +optional
	CheckpointAttempts int `json:"checkpointAttempts,omitempty"`

	// CheckpointError is the last failure reason, empty after success.
	// +optional
	CheckpointError string `json:"checkpointError,omitempty"`

	// LastCleanupGeneration is the generation whose cleanup finished.
	// +optional
	LastCleanupGeneration int64 `json:"lastCleanupGeneration,omitempty"`

	// CleanupState is pending|done|failed for the current generation.
	// +optional
	CleanupState string `json:"cleanupState,omitempty"`

	// CleanupAttempts counts failed cleanup attempts for the current generation.
	// +optional
	CleanupAttempts int `json:"cleanupAttempts,omitempty"`

	// CleanupError is the last cleanup failure, empty after success.
	// +optional
	CleanupError string `json:"cleanupError,omitempty"`

	// CleanupUsageBeforeBytes is the measured usage just before cleanup, so
	// reclaimed bytes can be verified from the same accounting source.
	// +optional
	CleanupUsageBeforeBytes int64 `json:"cleanupUsageBeforeBytes,omitempty"`

	// CleanupMeasured is true once reclaimed bytes came from the Summary API,
	// not from the app's filesystem estimate.
	// +optional
	CleanupMeasured bool `json:"cleanupMeasured,omitempty"`

	// LastCleanupReport is the last reclamation report.
	// +optional
	LastCleanupReport *CleanupReport `json:"lastCleanupReport,omitempty"`

	// conditions represent the current state of the StorageCheckpointPolicy resource.
	// Each condition has a unique type and reflects the status of a specific aspect of the resource.
	//
	// Standard condition types include:
	// - "Available": the resource is fully functional
	// - "Progressing": the resource is being created or updated
	// - "Degraded": the resource failed to reach or maintain its desired state
	//
	// The status of each condition is one of True, False, or Unknown.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// CleanupReport carries the four reclamation numbers separately (Section 10.6).
type CleanupReport struct {
	CandidateBytes int64 `json:"candidateBytes,omitempty"`
	UnlinkedBytes  int64 `json:"unlinkedBytes,omitempty"`
	HeldOpenBytes  int64 `json:"heldOpenBytes,omitempty"`
	ReclaimedBytes int64 `json:"reclaimedBytes,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// StorageCheckpointPolicy is the Schema for the storagecheckpointpolicies API
type StorageCheckpointPolicy struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of StorageCheckpointPolicy
	// +required
	Spec StorageCheckpointPolicySpec `json:"spec"`

	// status defines the observed state of StorageCheckpointPolicy
	// +optional
	Status StorageCheckpointPolicyStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// StorageCheckpointPolicyList contains a list of StorageCheckpointPolicy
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
