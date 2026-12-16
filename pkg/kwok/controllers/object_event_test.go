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

package controllers

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/clock"

	"sigs.k8s.io/kwok/pkg/apis/internalversion"
	"sigs.k8s.io/kwok/pkg/config"
	"sigs.k8s.io/kwok/pkg/config/resources"
	"sigs.k8s.io/kwok/pkg/utils/informer"
	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
)

// deleteStage deletes an object that is being deleted after 200 ms, as the Stage pod-delete does.
const deleteStage = `
apiVersion: kwok.x-k8s.io/v1alpha1
kind: Stage
metadata: {name: gone}
spec:
  resourceRef: {apiGroup: v1, kind: %s}
  selector:
    matchExpressions:
    - {key: .metadata.deletionTimestamp, operator: Exists}
  delay: {durationMilliseconds: 200}
  next:
    delete: true
`

func deleteLifecycle(t *testing.T, kind string) resources.Getter[lifecycle.Lifecycle] {
	t.Helper()
	stage, err := config.UnmarshalWithType[*internalversion.Stage](fmt.Sprintf(deleteStage, kind))
	if err != nil {
		t.Fatal(err)
	}
	lc, err := lifecycle.NewLifecycle([]*internalversion.Stage{stage})
	if err != nil {
		t.Fatal(err)
	}
	return resources.NewStaticGetter(lc)
}

// A DELETE with a grace period of 0 sends the update of the object and then its deletion.
func TestPodControllerUpdateThenDelete(t *testing.T) {
	cs := fake.NewClientset()
	var deletes atomic.Int32
	cs.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		deletes.Add(1)
		return true, nil, nil
	})
	pods, err := NewPodController(PodControllerConfig{
		Clock:                clock.RealClock{},
		TypedClient:          cs,
		NodeIP:               "10.0.0.1",
		CIDR:                 "10.0.0.1/24",
		Lifecycle:            deleteLifecycle(t, "Pod"),
		NodeGetFunc:          func(string) (*NodeInfo, bool) { return &NodeInfo{}, true },
		PlayStageParallelism: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan informer.Event[*corev1.Pod])
	if err := pods.Start(t.Context(), events); err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	for i := range 300 {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("p-%d", i), Namespace: "default", ResourceVersion: "10", DeletionTimestamp: &now,
		}, Spec: corev1.PodSpec{NodeName: "n"}}
		events <- informer.Event[*corev1.Pod]{Type: informer.Modified, Object: pod}
		events <- informer.Event[*corev1.Pod]{Type: informer.Deleted, Object: pod}
	}
	time.Sleep(700 * time.Millisecond)
	if got := deletes.Load(); got != 0 {
		t.Errorf("%d deletes of Pods that were deleted", got)
	}
}

func TestNodeControllerUpdateThenDelete(t *testing.T) {
	cs := fake.NewClientset()
	var deletes atomic.Int32
	cs.PrependReactor("delete", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		deletes.Add(1)
		return true, nil, nil
	})
	nodes, err := NewNodeController(NodeControllerConfig{
		TypedClient:          cs,
		NodeIP:               "10.0.0.1",
		Lifecycle:            deleteLifecycle(t, "Node"),
		PlayStageParallelism: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan informer.Event[*corev1.Node])
	if err := nodes.Start(t.Context(), events); err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	for i := range 300 {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("n-%d", i), ResourceVersion: "10", DeletionTimestamp: &now,
		}}
		events <- informer.Event[*corev1.Node]{Type: informer.Modified, Object: node}
		events <- informer.Event[*corev1.Node]{Type: informer.Deleted, Object: node}
	}
	time.Sleep(700 * time.Millisecond)
	if got := deletes.Load(); got != 0 {
		t.Errorf("%d deletes of Nodes that were deleted", got)
	}
}
