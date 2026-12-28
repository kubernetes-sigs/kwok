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
	"context"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	clocktesting "k8s.io/utils/clock/testing"

	"sigs.k8s.io/kwok/pkg/apis/internalversion"
	"sigs.k8s.io/kwok/pkg/config"
	"sigs.k8s.io/kwok/pkg/config/resources"
	"sigs.k8s.io/kwok/pkg/utils/informer"
	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
	utilsmaps "sigs.k8s.io/kwok/pkg/utils/maps"
	"sigs.k8s.io/kwok/pkg/utils/wait"
)

// deleteStage deletes an object that has a deletion timestamp, after the delay in its annotation.
const deleteStage = `
apiVersion: kwok.x-k8s.io/v1alpha1
kind: Stage
metadata: {name: gone}
spec:
  resourceRef: {apiGroup: v1, kind: %s}
  selector:
    matchExpressions:
    - {key: .metadata.deletionTimestamp, operator: Exists}
  delay:
    durationMilliseconds: 200
    durationFrom: {expressionFrom: '.metadata.annotations["delay"]'}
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

// recordDeletes returns a function that gives how many deletes were sent for each name.
func recordDeletes(f *k8stesting.Fake, resource string) func() map[string]int {
	var mut sync.Mutex
	deletes := map[string]int{}
	f.PrependReactor("delete", resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
		mut.Lock()
		defer mut.Unlock()
		deletes[action.(k8stesting.DeleteAction).GetName()]++
		return true, nil, nil
	})
	return func() map[string]int {
		mut.Lock()
		defer mut.Unlock()
		return maps.Clone(deletes)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	err := wait.Poll(t.Context(), func(context.Context) (bool, error) { return cond(), nil },
		wait.WithImmediate(), wait.WithInterval(time.Millisecond), wait.WithTimeout(10*time.Second))
	if err != nil {
		t.Fatalf("waiting for %s: %v", what, err)
	}
}

// updateThenDelete is a controller under test, seen from the outside.
type updateThenDelete[T runtime.Object] struct {
	clock   *clocktesting.FakeClock
	events  chan<- informer.Event[T]
	jobs    *utilsmaps.SyncMap[string, resourceStageJob[T]]
	deleted func() map[string]int
	newObj  func(name, delay string) T
	lastKey string
}

// run sends an update and then the deletion for the "gone" objects, and only an update for the "stay" objects.
func (u updateThenDelete[T]) run(t *testing.T) {
	t.Helper()
	const n = 300
	for i := range n {
		gone := u.newObj(fmt.Sprintf("gone-%d", i), "200ms")
		u.events <- informer.Event[T]{Type: informer.Modified, Object: gone}
		u.events <- informer.Event[T]{Type: informer.Deleted, Object: gone}
		u.events <- informer.Event[T]{Type: informer.Modified, Object: u.newObj(fmt.Sprintf("stay-%d", i), "200ms")}
	}
	u.events <- informer.Event[T]{Type: informer.Modified, Object: u.newObj("last", "400ms")}

	// The events are handled in order, so the ones before "last" are done once it has a job.
	eventually(t, `the job of "last"`, func() bool { _, ok := u.jobs.Load(u.lastKey); return ok })

	// "last" is due after the other jobs and one worker plays them, so the others are played once "last" is deleted.
	// The step is repeated because the queue can miss a step that comes just before it starts to wait.
	eventually(t, `the delete of "last"`, func() bool { u.clock.Step(time.Second); return u.deleted()["last"] > 0 })

	got := u.deleted()
	var again, other int
	for i := range n {
		if got[fmt.Sprintf("gone-%d", i)] != 0 {
			again++
		}
		if got[fmt.Sprintf("stay-%d", i)] != 1 {
			other++
		}
	}
	if again != 0 {
		t.Errorf("%d of %d objects that were deleted got another delete", again, n)
	}
	if other != 0 {
		t.Errorf("%d of %d objects that were not deleted did not get exactly one delete", other, n)
	}
	if got["last"] != 1 {
		t.Errorf("%d deletes of last, want 1", got["last"])
	}
}

func TestPodControllerUpdateThenDelete(t *testing.T) {
	cs := fake.NewClientset()
	fc := clocktesting.NewFakeClock(time.Now())
	pods, err := NewPodController(PodControllerConfig{
		Clock:                fc,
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
	updateThenDelete[*corev1.Pod]{
		clock:   fc,
		events:  events,
		jobs:    &pods.delayQueueMapping,
		deleted: recordDeletes(&cs.Fake, "pods"),
		newObj: func(name, delay string) *corev1.Pod {
			now := metav1.Now()
			return &corev1.Pod{
				Name:              name,
				Namespace:         "default",
				ResourceVersion:   "10",
				DeletionTimestamp: &now,
				Annotations:       map[string]string{"delay": delay},
				Spec:              corev1.PodSpec{NodeName: "n"},
			}
		},
		lastKey: "default/last",
	}.run(t)
}

func TestNodeControllerUpdateThenDelete(t *testing.T) {
	cs := fake.NewClientset()
	fc := clocktesting.NewFakeClock(time.Now())
	nodes, err := NewNodeController(NodeControllerConfig{
		Clock:                fc,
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
	updateThenDelete[*corev1.Node]{
		clock:   fc,
		events:  events,
		jobs:    &nodes.delayQueueMapping,
		deleted: recordDeletes(&cs.Fake, "nodes"),
		newObj: func(name, delay string) *corev1.Node {
			now := metav1.Now()
			return &corev1.Node{
				Name:              name,
				ResourceVersion:   "10",
				DeletionTimestamp: &now,
				Annotations:       map[string]string{"delay": delay},
			}
		},
		lastKey: "last",
	}.run(t)
}

func TestStageControllerUpdateThenDelete(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	fc := clocktesting.NewFakeClock(time.Now())
	stages, err := NewStageController(StageControllerConfig{
		Clock:                fc,
		DynamicClient:        client,
		GVR:                  corev1.SchemeGroupVersion.WithResource("configmaps"),
		Lifecycle:            deleteLifecycle(t, "ConfigMap"),
		PlayStageParallelism: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan informer.Event[*unstructured.Unstructured])
	if err := stages.Start(t.Context(), events); err != nil {
		t.Fatal(err)
	}
	updateThenDelete[*unstructured.Unstructured]{
		clock:   fc,
		events:  events,
		jobs:    &stages.delayQueueMapping,
		deleted: recordDeletes(&client.Fake, "configmaps"),
		newObj: func(name, delay string) *unstructured.Unstructured {
			return &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata": map[string]any{
					"name":              name,
					"namespace":         "default",
					"resourceVersion":   "10",
					"deletionTimestamp": "2026-01-01T00:00:00Z",
					"annotations":       map[string]any{"delay": delay},
				},
			}}
		},
		lastKey: "default/last",
	}.run(t)
}
