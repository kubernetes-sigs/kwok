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
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func testNode(name string, status corev1.ConditionStatus) *corev1.Node {
	return &corev1.Node{
		Name: name,
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse},
				{Type: corev1.NodeReady, Status: status},
			},
		},
	}
}

func testPod(name string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		Name: name, Namespace: metav1.NamespaceDefault,
		Status: corev1.PodStatus{Phase: phase},
	}
}

func TestNodeReady(t *testing.T) {
	for _, tc := range []struct {
		name string
		node *corev1.Node
		want bool
	}{
		{"ready", testNode("n", corev1.ConditionTrue), true},
		{"not ready", testNode("n", corev1.ConditionFalse), false},
		{"unknown", testNode("n", corev1.ConditionUnknown), false},
		{"no conditions", &corev1.Node{}, false},
	} {
		if got := nodeReady(tc.node); got != tc.want {
			t.Errorf("%s: nodeReady() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestPodRunning(t *testing.T) {
	if !podRunning(testPod("p", corev1.PodRunning)) {
		t.Error("a running Pod is not counted")
	}
	if podRunning(testPod("p", corev1.PodPending)) || podRunning(&corev1.Pod{}) {
		t.Error("a Pod that is not running is counted")
	}
}

func TestTracker(t *testing.T) {
	tr := newTracker()
	check := func(step string, wantGot, wantTotal int) {
		t.Helper()
		if got, total := tr.counts(); got != wantGot || total != wantTotal {
			t.Fatalf("%s: counts() = %d/%d, want %d/%d", step, got, total, wantGot, wantTotal)
		}
	}

	tr.set("a", true)
	tr.set("a", true)
	tr.set("b", false)
	check("a ready twice, b not ready", 1, 2)

	tr.set("a", false)
	check("a turned not ready", 0, 2)

	tr.set("b", true)
	tr.set("b", true)
	check("b ready twice", 1, 2)

	tr.remove("b")
	tr.remove("b")
	check("b deleted twice", 0, 1)
}

// fakeProducer is a producer that ends when the test says so.
type fakeProducer struct {
	startErr error
	started  chan struct{}
	exit     chan error
}

func newFakeProducer() *fakeProducer {
	return &fakeProducer{started: make(chan struct{}), exit: make(chan error, 1)}
}

func (p *fakeProducer) Start() error {
	close(p.started)
	return p.startErr
}
func (p *fakeProducer) Wait() error { return <-p.exit }

type stepResult struct {
	elapsed time.Duration
	err     error
}

// fakeStep runs a step on a fake cluster whose watch the test controls.
type fakeStep struct {
	t        *testing.T
	watcher  *watch.RaceFreeFakeWatcher
	producer *fakeProducer
	result   chan stepResult
	run      func()
}

// newFakeStep prepares a step on a fake cluster whose list has the objects and whose watch is the watcher of the step.
func newFakeStep(t *testing.T, timeout time.Duration, resource string, tgt target, want int, limits stepLimits, objects ...runtime.Object) *fakeStep {
	t.Helper()
	cs := fake.NewClientset(objects...)
	s := &fakeStep{t: t, watcher: watch.NewRaceFreeFake(), producer: newFakeProducer(), result: make(chan stepResult, 1)}
	cs.PrependWatchReactor(resource, k8stesting.DefaultWatchReactor(s.watcher, nil))

	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	t.Cleanup(cancel)
	s.run = func() {
		go func() {
			elapsed, err := runStep(ctx, t, cs, tgt, want, limits, func(context.Context) producer { return s.producer })
			s.result <- stepResult{elapsed, err}
		}()
	}
	return s
}

// startStep runs the step at once.
func startStep(t *testing.T, timeout time.Duration, resource string, tgt target, want int, limits stepLimits, objects ...runtime.Object) *fakeStep {
	t.Helper()
	s := newFakeStep(t, timeout, resource, tgt, want, limits, objects...)
	s.run()
	return s
}

func startNodeStep(t *testing.T, want int) *fakeStep {
	t.Helper()
	return startStep(t, 10*time.Second, "nodes", nodeTarget, want, stepLimits{})
}

// finish waits for the result of the step.
func (s *fakeStep) finish() stepResult {
	s.t.Helper()
	select {
	case r := <-s.result:
		return r
	case <-time.After(10 * time.Second):
		s.t.Fatal("the step did not end")
		return stepResult{}
	}
}

// stillRunning checks that the step does not end soon.
func (s *fakeStep) stillRunning(why string) {
	s.t.Helper()
	select {
	case r := <-s.result:
		s.t.Fatalf("the step ended (%v) but %s", r.err, why)
	case <-time.After(200 * time.Millisecond):
	}
}

func (s *fakeStep) mustSucceed() stepResult {
	s.t.Helper()
	r := s.finish()
	if r.err != nil {
		s.t.Fatalf("the step failed: %v", r.err)
	}
	return r
}

func TestRunStepEndsAtTheEventNotAtAPoll(t *testing.T) {
	// A step that checks the count only at a poll could not end before the poll, one hour from now.
	old := pollInterval
	pollInterval = time.Hour
	t.Cleanup(func() { pollInterval = old })

	// The producer exits first, so that only an event can end the step.
	s := startNodeStep(t, 2)
	s.producer.exit <- nil
	s.stillRunning("no Node is ready")

	s.watcher.Add(testNode("n1", corev1.ConditionTrue))
	s.watcher.Add(testNode("n2", corev1.ConditionTrue))
	if r := s.mustSucceed(); r.elapsed > 5*time.Second {
		t.Fatalf("the step took %v", r.elapsed)
	}
}

func TestRunStepUncountsANodeThatTurnsNotReady(t *testing.T) {
	s := startNodeStep(t, 2)
	s.watcher.Add(testNode("n1", corev1.ConditionTrue))
	s.watcher.Add(testNode("n2", corev1.ConditionTrue))
	s.watcher.Modify(testNode("n2", corev1.ConditionFalse))
	s.producer.exit <- nil
	s.stillRunning("a Node that is NotReady was counted")

	s.watcher.Modify(testNode("n2", corev1.ConditionTrue))
	s.mustSucceed()
}

func TestRunStepUncountsADeletedNode(t *testing.T) {
	s := startNodeStep(t, 1)
	s.watcher.Add(testNode("n1", corev1.ConditionTrue))
	s.watcher.Add(testNode("n2", corev1.ConditionTrue))
	s.producer.exit <- nil
	s.stillRunning("two Nodes exist and one is wanted")

	s.watcher.Delete(testNode("n2", corev1.ConditionTrue))
	s.mustSucceed()
}

func TestRunStepWaitsForTheProducer(t *testing.T) {
	s := startNodeStep(t, 1)
	s.watcher.Add(testNode("n1", corev1.ConditionTrue))
	<-s.producer.started
	s.stillRunning("the producer is still running")

	s.producer.exit <- nil
	if r := s.mustSucceed(); r.elapsed < 200*time.Millisecond {
		t.Fatalf("the step took %v, less than the time the producer ran", r.elapsed)
	}
}

func TestRunStepFailsWhenTheProducerFails(t *testing.T) {
	s := startNodeStep(t, 1)
	s.watcher.Add(testNode("n1", corev1.ConditionTrue))
	s.producer.exit <- errors.New("scale failed")

	if r := s.finish(); r.err == nil || !strings.Contains(r.err.Error(), "producer failed: scale failed") {
		t.Fatalf("the error is %v, want the failure of the producer", r.err)
	}
}

func TestRunStepFailsWhenTheProducerDoesNotStart(t *testing.T) {
	s := newFakeStep(t, 10*time.Second, "nodes", nodeTarget, 1, stepLimits{})
	s.producer.startErr = errors.New("no such command")
	s.run()

	if r := s.finish(); r.err == nil || !strings.Contains(r.err.Error(), "no such command") {
		t.Fatalf("the error is %v, want the error of the start", r.err)
	}
}

func TestRunStepFailsOnAStall(t *testing.T) {
	oldPoll, oldStall := pollInterval, stallWindow
	pollInterval, stallWindow = 10*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { pollInterval, stallWindow = oldPoll, oldStall })

	s := startNodeStep(t, 5)
	s.watcher.Add(testNode("n1", corev1.ConditionTrue))
	s.watcher.Add(testNode("n2", corev1.ConditionTrue))

	r := s.finish()
	if r.err == nil || !strings.Contains(r.err.Error(), "stalled at 2/2 => 5") {
		t.Fatalf("the error is %v, want a stall at 2/2", r.err)
	}
	if errors.Is(r.err, context.DeadlineExceeded) || r.elapsed > 5*time.Second {
		t.Fatalf("the step ended by its timeout and not by the stall check: %v after %v", r.err, r.elapsed)
	}
}

func TestRunStepKeepsGoingWhileItGetsCloser(t *testing.T) {
	oldPoll, oldStall := pollInterval, stallWindow
	pollInterval, stallWindow = 10*time.Millisecond, 600*time.Millisecond
	t.Cleanup(func() { pollInterval, stallWindow = oldPoll, oldStall })

	// The step takes longer than the stall window, but a Node becomes ready before each window ends.
	s := startNodeStep(t, 4)
	for i := range 4 {
		time.Sleep(250 * time.Millisecond)
		s.watcher.Add(testNode("n"+strconv.Itoa(i), corev1.ConditionTrue))
	}
	s.producer.exit <- nil
	s.mustSucceed()
}

func TestRunStepOscillationIsNotProgress(t *testing.T) {
	oldPoll, oldStall := pollInterval, stallWindow
	pollInterval, stallWindow = 10*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { pollInterval, stallWindow = oldPoll, oldStall })

	s := startNodeStep(t, 5)
	s.watcher.Add(testNode("n1", corev1.ConditionTrue))
	s.watcher.Add(testNode("n2", corev1.ConditionTrue))

	// A Node that turns NotReady and Ready again gets no closer to the goal, so the stall must be
	// found while it keeps doing that.
	for i := range 120 {
		status := corev1.ConditionFalse
		if i%2 == 1 {
			status = corev1.ConditionTrue
		}
		s.watcher.Modify(testNode("n2", status))
		select {
		case r := <-s.result:
			if r.err == nil || !strings.Contains(r.err.Error(), "stalled") {
				t.Fatalf("the error is %v, want a stall", r.err)
			}
			return
		case <-time.After(15 * time.Millisecond):
		}
	}
	t.Fatal("the changes of a Node that turns NotReady and Ready again were taken as progress")
}

func TestRunStepReportsTheCountAtTheTimeout(t *testing.T) {
	s := startStep(t, 300*time.Millisecond, "nodes", nodeTarget, 5, stepLimits{})
	s.watcher.Add(testNode("n1", corev1.ConditionTrue))
	s.watcher.Add(testNode("n2", corev1.ConditionFalse))

	r := s.finish()
	if !errors.Is(r.err, context.DeadlineExceeded) || !strings.Contains(r.err.Error(), "1/2 => 5") {
		t.Fatalf("the error is %v, want the deadline with the count 1/2", r.err)
	}
}

func TestRunStepFailsOnAGapThatStays(t *testing.T) {
	oldPoll := pollInterval
	pollInterval = 10 * time.Millisecond
	t.Cleanup(func() { pollInterval = oldPoll })

	s := startStep(t, 10*time.Second, "nodes", nodeTarget, 5, stepLimits{gap: 1, tolerance: 2})
	s.watcher.Add(testNode("n1", corev1.ConditionTrue))
	s.watcher.Add(testNode("n2", corev1.ConditionFalse))
	s.watcher.Add(testNode("n3", corev1.ConditionFalse))

	if r := s.finish(); r.err == nil || !strings.Contains(r.err.Error(), "gap too large, actual: 2, expected: 1") {
		t.Fatalf("the error is %v, want the gap", r.err)
	}
}

func TestRunStepStartsFromTheObjectsThatExist(t *testing.T) {
	// A delete step starts with the Pods in the list. It ends when the last one is deleted, and the
	// Pods that are not running, or not ready, are counted as existing.
	s := startStep(t, 10*time.Second, "pods", podTarget, 0, stepLimits{},
		testPod("p1", corev1.PodRunning), testPod("p2", corev1.PodPending))
	s.producer.exit <- nil
	s.stillRunning("two Pods still exist")

	s.watcher.Delete(testPod("p1", corev1.PodRunning))
	s.stillRunning("one Pod still exists")

	s.watcher.Delete(testPod("p2", corev1.PodPending))
	s.mustSucceed()
}

func TestRunStepEndsWhenThereIsNothingToDelete(t *testing.T) {
	s := startStep(t, 10*time.Second, "pods", podTarget, 0, stepLimits{})
	s.producer.exit <- nil
	s.mustSucceed()
}
