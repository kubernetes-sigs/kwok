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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"sigs.k8s.io/kwok/pkg/apis/internalversion"
	"sigs.k8s.io/kwok/pkg/config"
	"sigs.k8s.io/kwok/pkg/config/resources"
	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
)

// markStage patches an object that has no "done" annotation, tickStage patches every object and so matches its own result,
// delayedStage patches an object with the label enabled=yes after the delay in its annotation, twoStepStage patches in two steps
// until the second one is done, and seenStage only sends an event.
const (
	markStage = `
apiVersion: kwok.x-k8s.io/v1alpha1
kind: Stage
metadata: {name: mark}
spec:
  resourceRef: {apiGroup: v1, kind: %s}
  selector:
    matchExpressions:
    - {key: '.metadata.annotations["done"]', operator: DoesNotExist}
  next:
    patches:
    - root: metadata
      type: merge
      template: |
        annotations:
          done: "{{ .metadata.resourceVersion }}"
`
	tickStage = `
apiVersion: kwok.x-k8s.io/v1alpha1
kind: Stage
metadata: {name: tick}
spec:
  resourceRef: {apiGroup: v1, kind: %s}
  selector:
    matchExpressions:
    - {key: .metadata.name, operator: Exists}
  next:
    patches:
    - root: metadata
      type: merge
      template: |
        annotations:
          tick: "{{ .metadata.resourceVersion }}"
`
	twoStepStage = `
apiVersion: kwok.x-k8s.io/v1alpha1
kind: Stage
metadata: {name: two-steps}
spec:
  resourceRef: {apiGroup: v1, kind: %s}
  selector:
    matchExpressions:
    - {key: '.metadata.annotations["two"]', operator: DoesNotExist}
  next:
    patches:
    - root: metadata
      type: merge
      template: |
        annotations:
          one: "1"
    - root: metadata
      type: merge
      template: |
        annotations:
          two: "1"
`
	seenStage = `
apiVersion: kwok.x-k8s.io/v1alpha1
kind: Stage
metadata: {name: seen}
spec:
  resourceRef: {apiGroup: v1, kind: %s}
  selector:
    matchExpressions:
    - {key: .metadata.name, operator: Exists}
  next:
    event: {type: Normal, reason: Seen, message: seen}
`
	delayedStage = `
apiVersion: kwok.x-k8s.io/v1alpha1
kind: Stage
metadata: {name: delayed}
spec:
  resourceRef: {apiGroup: v1, kind: %s}
  selector:
    matchExpressions:
    - {key: '.metadata.labels["enabled"]', operator: In, values: ["yes"]}
  delay:
    durationMilliseconds: 300
    durationFrom: {expressionFrom: '.metadata.annotations["delay"]'}
  next:
    patches:
    - root: metadata
      type: merge
      template: |
        annotations:
          done: "{{ .metadata.resourceVersion }}"
`
)

// stageLifecycle parses a Stage template that has a %s for the kind of its resource.
func stageLifecycle(t *testing.T, tmpl, kind string) resources.Getter[lifecycle.Lifecycle] {
	t.Helper()
	return parseLifecycle(t, fmt.Sprintf(tmpl, kind))
}

// parseLifecycle parses a Stage.
func parseLifecycle(t *testing.T, text string) resources.Getter[lifecycle.Lifecycle] {
	t.Helper()
	stage, err := config.UnmarshalWithType[*internalversion.Stage](text)
	if err != nil {
		t.Fatal(err)
	}
	lc, err := lifecycle.NewLifecycle([]*internalversion.Stage{stage})
	if err != nil {
		t.Fatal(err)
	}
	return resources.NewStaticGetter(lc)
}

func podObj(name, resourceVersion string) *corev1.Pod {
	return &corev1.Pod{Name: name, Namespace: "default", ResourceVersion: resourceVersion, Spec: corev1.PodSpec{NodeName: "n"}}
}

func nodeObj(name, resourceVersion string) *corev1.Node {
	return &corev1.Node{Name: name, ResourceVersion: resourceVersion}
}

func configMapObj(name, resourceVersion string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": name, "namespace": "default", "resourceVersion": resourceVersion},
	}}
}

// size is the number of objects that the scheduler keeps a state for.
func (s *stageJobScheduler[T]) size() int {
	s.mut.Lock()
	defer s.mut.Unlock()
	return len(s.keys)
}

// pendingOf tells whether an event waits while the job of the object is played.
func (s *stageJobScheduler[T]) pendingOf(key string) bool {
	s.mut.Lock()
	defer s.mut.Unlock()
	st := s.keys[key]
	return st != nil && st.pending != nil
}

// has tells whether the object has a queued, an active or a pending job.
func (s *stageJobScheduler[T]) has(key string) bool {
	s.mut.Lock()
	defer s.mut.Unlock()

	st := s.keys[key]
	return st != nil && (st.queued != nil || st.active != nil || st.pending != nil)
}

// readyNode is a Node that the heartbeat Stage matches.
func readyNode(name, resourceVersion string) *corev1.Node {
	node := nodeObj(name, resourceVersion)
	node.Status.Phase = corev1.NodeRunning
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	return node
}
