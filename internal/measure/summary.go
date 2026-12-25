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

// Package measure reads ephemeral-storage usage from the kubelet Summary API.
// It returns only bytes and timestamps.
// Prediction lives in another package.
package measure

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// Sample holds one timestamped ephemeral-storage reading for a Pod.
type Sample struct {
	// Time is the kubelet timestamp for the reading.
	Time time.Time
	// Fetched records when the controller received the reading.
	// Poll scheduling uses Fetched.
	Fetched   time.Time
	UsedBytes int64
}

// PodUsage holds one Pod reading from a node Summary API.
type PodUsage struct {
	UID       types.UID
	Namespace string
	Name      string
	// Time is the kubelet timestamp for this reading.
	Time      time.Time
	UsedBytes int64
	// Measured is false without an ephemeral-storage block for this Pod.
	// Older kubelets can omit this block.
	// Callers must not read UsedBytes in that case.
	Measured bool
}

// Provider returns ephemeral-storage usage for each Pod on a node.
type Provider interface {
	PodUsage(ctx context.Context, node string) (map[types.UID]PodUsage, error)
}

// Kubelet reads the Summary API through the API server node proxy.
// The verified path on k3s v1.37 is /api/v1/nodes/<node>/proxy/stats/summary.
// The nodes/stats path does not exist on k3s v1.37. RBAC uses nodes/proxy.
type Kubelet struct {
	client kubernetes.Interface
}

// summaryTimeout bounds one Summary API call.
// A hung kubelet must not freeze Policy polling.
// Polling must not wait for a process restart.
const summaryTimeout = 5 * time.Second

// NewKubelet returns a Provider that uses the Kubernetes API.
func NewKubelet(client kubernetes.Interface) *Kubelet {
	return &Kubelet{client: client}
}

// PodUsage fetches one node Summary API response.
// It then parses the response.
func (k *Kubelet) PodUsage(ctx context.Context, node string) (map[types.UID]PodUsage, error) {
	ctx, cancel := context.WithTimeout(ctx, summaryTimeout)
	defer cancel()
	raw, err := k.client.CoreV1().RESTClient().Get().
		Resource("nodes").Name(node).SubResource("proxy").Suffix("stats/summary").
		DoRaw(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetch summary for node %s: %w", node, err)
	}
	return Parse(raw)
}

// Parse normalizes a Summary API response.
// It decodes only the fields that MAYDAY uses.
// It ignores unknown fields on purpose.
func Parse(raw []byte) (map[types.UID]PodUsage, error) {
	var summary struct {
		Pods []struct {
			PodRef struct {
				Name      string    `json:"name"`
				Namespace string    `json:"namespace"`
				UID       types.UID `json:"uid"`
			} `json:"podRef"`
			EphemeralStorage *fsStats `json:"ephemeral-storage"`
		} `json:"pods"`
	}
	if err := json.Unmarshal(raw, &summary); err != nil {
		return nil, fmt.Errorf("decode summary: %w", err)
	}

	usage := make(map[types.UID]PodUsage, len(summary.Pods))
	for _, pod := range summary.Pods {
		if pod.PodRef.UID == "" {
			continue
		}
		p := PodUsage{
			UID:       pod.PodRef.UID,
			Namespace: pod.PodRef.Namespace,
			Name:      pod.PodRef.Name,
			Measured:  pod.EphemeralStorage != nil,
		}
		if pod.EphemeralStorage != nil {
			p.Time = pod.EphemeralStorage.Time.Time
			p.UsedBytes = pod.EphemeralStorage.UsedBytes
		}
		usage[p.UID] = p
	}
	return usage, nil
}

// fsStats matches the kubelet filesystem statistics shape.
type fsStats struct {
	Time      metav1.Time `json:"time"`
	UsedBytes int64       `json:"usedBytes"`
}
