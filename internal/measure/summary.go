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
// It returns bytes and timestamps only; prediction lives in another package.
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

// Sample is one timestamped ephemeral-storage reading for a Pod.
type Sample struct {
	// Time is the kubelet's own timestamp for the reading.
	Time time.Time
	// Fetched is when the controller received it; poll scheduling uses this.
	Fetched   time.Time
	UsedBytes int64
}

// PodUsage is one Pod's reading from a node's Summary API.
type PodUsage struct {
	UID       types.UID
	Namespace string
	Name      string
	// Time is the kubelet's timestamp for this reading.
	Time      time.Time
	UsedBytes int64
	// Measured is false when the kubelet sent no ephemeral-storage block for
	// this Pod (older kubelets). Callers must not read UsedBytes then.
	Measured bool
	// Containers and Volumes are attribution only, never the trigger: a Pod's
	// containers share one ephemeral-storage budget.
	Containers map[string]int64
	Volumes    map[string]int64
}

// Provider returns ephemeral-storage usage for every Pod on a node.
type Provider interface {
	PodUsage(ctx context.Context, node string) (map[types.UID]PodUsage, error)
}

// Kubelet reads the Summary API through the API server node proxy.
// Verified path on k3s v1.37: /api/v1/nodes/<node>/proxy/stats/summary.
// The nodes/stats path does not exist there, and RBAC is nodes/proxy.
type Kubelet struct {
	client kubernetes.Interface
}

// summaryTimeout bounds one Summary API call: a hung kubelet must not
// freeze a Policy's polling until the process restarts.
const summaryTimeout = 5 * time.Second

// NewKubelet returns a Provider backed by the Kubernetes API.
func NewKubelet(client kubernetes.Interface) *Kubelet {
	return &Kubelet{client: client}
}

// PodUsage fetches and parses one node's Summary API response.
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

// Parse normalises a Summary API response. Only the fields MAYDAY uses are
// decoded; unknown fields are ignored on purpose.
func Parse(raw []byte) (map[types.UID]PodUsage, error) {
	var summary struct {
		Pods []struct {
			PodRef struct {
				Name      string    `json:"name"`
				Namespace string    `json:"namespace"`
				UID       types.UID `json:"uid"`
			} `json:"podRef"`
			EphemeralStorage *fsStats `json:"ephemeral-storage"`
			Containers       []struct {
				Name   string   `json:"name"`
				Rootfs *fsStats `json:"rootfs"`
				Logs   *fsStats `json:"logs"`
			} `json:"containers"`
			Volume []struct {
				Name      string `json:"name"`
				UsedBytes int64  `json:"usedBytes"`
			} `json:"volume"`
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
			UID:        pod.PodRef.UID,
			Namespace:  pod.PodRef.Namespace,
			Name:       pod.PodRef.Name,
			Measured:   pod.EphemeralStorage != nil,
			Containers: make(map[string]int64, len(pod.Containers)),
			Volumes:    make(map[string]int64, len(pod.Volume)),
		}
		if pod.EphemeralStorage != nil {
			p.Time = pod.EphemeralStorage.Time.Time
			p.UsedBytes = pod.EphemeralStorage.UsedBytes
		}
		for _, c := range pod.Containers {
			var bytes int64
			if c.Rootfs != nil {
				bytes += c.Rootfs.UsedBytes
			}
			if c.Logs != nil {
				bytes += c.Logs.UsedBytes
			}
			p.Containers[c.Name] = bytes
		}
		for _, v := range pod.Volume {
			p.Volumes[v.Name] = v.UsedBytes
		}
		usage[p.UID] = p
	}
	return usage, nil
}

// fsStats is the shape the kubelet uses for filesystem statistics.
type fsStats struct {
	Time      metav1.Time `json:"time"`
	UsedBytes int64       `json:"usedBytes"`
}
