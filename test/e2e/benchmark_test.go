/*
Copyright 2026 The Kubernetes Authors.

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

package e2e

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func nodeWithReady(status corev1.ConditionStatus) corev1.Node {
	return corev1.Node{
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse},
				{Type: corev1.NodeReady, Status: status},
			},
		},
	}
}

func TestReadyNodes(t *testing.T) {
	nodes := []corev1.Node{
		nodeWithReady(corev1.ConditionTrue),
		nodeWithReady(corev1.ConditionFalse),
		nodeWithReady(corev1.ConditionUnknown),
		{},
	}
	if got := readyNodes(nodes); got != 1 {
		t.Fatalf("readyNodes() = %d, want 1", got)
	}

	// A node that becomes NotReady after it was Ready is no longer counted.
	nodes[0] = nodeWithReady(corev1.ConditionFalse)
	if got := readyNodes(nodes); got != 0 {
		t.Fatalf("readyNodes() after a node turned NotReady = %d, want 0", got)
	}
}

func TestRunningPods(t *testing.T) {
	pods := []corev1.Pod{
		{Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		{Status: corev1.PodStatus{Phase: corev1.PodPending}},
		{},
	}
	if got := runningPods(pods); got != 1 {
		t.Fatalf("runningPods() = %d, want 1", got)
	}
}
