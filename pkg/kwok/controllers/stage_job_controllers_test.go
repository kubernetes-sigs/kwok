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
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	clocktesting "k8s.io/utils/clock/testing"

	nodeheartbeatwithlease "sigs.k8s.io/kwok/kustomize/stage/node/heartbeat-with-lease"
	"sigs.k8s.io/kwok/pkg/config/resources"
	"sigs.k8s.io/kwok/pkg/utils/informer"
	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
)

type delayedOlderCase struct {
	name         string
	stage        string
	firstPlay    bool
	eventVersion string
	want         int32
}

var delayedOlderCases = []delayedOlderCase{
	{"old_after_success", markStage, true, "2", 1},
	{"own_echo_after_success", tickStage, true, "3", 2},
	{"no_previous_write", markStage, false, "2", 1},
}

// delayedOlderAfterWrite plays a Stage from version 1 while another writer makes version 2. The patch returns version 3 and the
// job ends, and only then does the watch deliver version 2. The fake client has no watch, so the events are sent by the test,
// and a marker object, played by the only worker, shows that the jobs before it have ended. start builds a controller that
// plays the given lifecycle and returns the channel of its events.
func delayedOlderAfterWrite[T interface {
	runtime.Object
	metav1.Object
}](t *testing.T, tc delayedOlderCase, f *k8stesting.Fake, resource, kind string, newObj func(name, resourceVersion string) T, start func(lc resources.Getter[lifecycle.Lifecycle]) chan<- informer.Event[T]) {
	t.Helper()
	var patches atomic.Int32
	patchStarted, patchRelease := make(chan struct{}), make(chan struct{})
	releasePatch := sync.OnceFunc(func() { close(patchRelease) })
	t.Cleanup(releasePatch)
	markers := make(chan string, 2)
	f.PrependReactor("patch", resource, func(a k8stesting.Action) (bool, runtime.Object, error) {
		name := a.(k8stesting.PatchAction).GetName()
		if name == "p" {
			if n := patches.Add(1); tc.firstPlay && n == 1 {
				close(patchStarted)
				<-patchRelease
			}
		} else {
			markers <- name
		}
		result := newObj(name, "3")
		result.SetAnnotations(map[string]string{"done": "1"})
		if tc.stage == tickStage {
			result.SetAnnotations(map[string]string{"tick": "1"})
		}
		return true, result, nil
	})
	events := start(stageLifecycle(t, tc.stage, kind))

	send := func(typ informer.EventType, obj T) {
		t.Helper()
		select {
		case events <- informer.Event[T]{Type: typ, Object: obj}:
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
	barrier := func(name string) {
		t.Helper()
		send(informer.Added, newObj(name, "1"))
		select {
		case got := <-markers:
			if got != name {
				t.Fatalf("marker = %s, want %s", got, name)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for marker %s", name)
		}
	}

	eventType := informer.Added
	if tc.firstPlay {
		send(informer.Added, newObj("p", "1"))
		select {
		case <-patchStarted:
		case <-time.After(10 * time.Second):
			t.Fatal("the first patch did not start")
		}
		releasePatch()
		barrier("m1")
		if got := patches.Load(); got != 1 {
			t.Fatalf("patches before the late event = %d, want 1", got)
		}
		eventType = informer.Modified
	}

	late := newObj("p", tc.eventVersion)
	if tc.eventVersion == "3" {
		late.SetAnnotations(map[string]string{"tick": "1"})
	} else {
		late.SetLabels(map[string]string{"other-writer": "updated-while-the-patch-was-in-flight"})
	}
	send(eventType, late)
	barrier("m2")
	if got := patches.Load(); got != tc.want {
		t.Errorf("patches = %d, want %d", got, tc.want)
	}
}

func TestPodControllerDelayedOlderAfterWrite(t *testing.T) {
	for _, tc := range delayedOlderCases {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewClientset()
			delayedOlderAfterWrite(t, tc, &cs.Fake, "pods", "Pod", podObj, func(lc resources.Getter[lifecycle.Lifecycle]) chan<- informer.Event[*corev1.Pod] {
				pods := testPods(t, clocktesting.NewFakeClock(time.Now()), cs, lc, nil)
				events := make(chan informer.Event[*corev1.Pod])
				if err := pods.Start(t.Context(), events); err != nil {
					t.Fatal(err)
				}
				return events
			})
		})
	}
}

func TestNodeControllerDelayedOlderAfterWrite(t *testing.T) {
	for _, tc := range delayedOlderCases {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewClientset()
			delayedOlderAfterWrite(t, tc, &cs.Fake, "nodes", "Node", nodeObj, func(lc resources.Getter[lifecycle.Lifecycle]) chan<- informer.Event[*corev1.Node] {
				nodes := testNodes(t, clocktesting.NewFakeClock(time.Now()), cs, lc, nil)
				events := make(chan informer.Event[*corev1.Node])
				if err := nodes.Start(t.Context(), events); err != nil {
					t.Fatal(err)
				}
				return events
			})
		})
	}
}

func TestStageControllerDelayedOlderAfterWrite(t *testing.T) {
	for _, tc := range delayedOlderCases {
		t.Run(tc.name, func(t *testing.T) {
			client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
			delayedOlderAfterWrite(t, tc, &client.Fake, "configmaps", "ConfigMap", configMapObj, func(lc resources.Getter[lifecycle.Lifecycle]) chan<- informer.Event[*unstructured.Unstructured] {
				stages := testStages(t, clocktesting.NewFakeClock(time.Now()), client, lc, nil)
				events := make(chan informer.Event[*unstructured.Unstructured])
				if err := stages.Start(t.Context(), events); err != nil {
					t.Fatal(err)
				}
				return events
			})
		})
	}
}

// TestPodControllerNewerNoMatchKeepsOlderJob documents what stays as it is: a newer event that matches no Stage does not cancel the
// queued job of the older event, so that job is still played.
func TestPodControllerNewerNoMatchKeepsOlderJob(t *testing.T) {
	tests := []struct {
		name      string
		queued    bool
		matches   bool
		want      int32
		wantStamp string
	}{
		{"no_match_after_queued", true, false, 1, `"done":"4"`},
		{"matching_newer_replaces", true, true, 1, `"done":"5"`},
		{"no_prior_job", false, false, 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := clocktesting.NewFakeClock(time.Now())
			cs := fake.NewClientset()
			var patches atomic.Int32
			var mut sync.Mutex
			var lastPatch string
			markerPatched := make(chan struct{})
			cs.PrependReactor("patch", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				p := a.(k8stesting.PatchAction)
				switch p.GetName() {
				case "p":
					patches.Add(1)
					mut.Lock()
					lastPatch = string(p.GetPatch())
					mut.Unlock()
				case "marker":
					close(markerPatched)
				}
				return true, delayedPod(p.GetName(), "6", "yes"), nil
			})
			c, err := NewPodController(PodControllerConfig{
				Clock:                fc,
				TypedClient:          cs,
				NodeIP:               "10.0.0.1",
				CIDR:                 "10.0.0.1/24",
				Lifecycle:            stageLifecycle(t, delayedStage, "Pod"),
				NodeGetFunc:          func(string) (*NodeInfo, bool) { return &NodeInfo{}, true },
				PlayStageParallelism: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			events := make(chan informer.Event[*corev1.Pod])
			if err := c.Start(t.Context(), events); err != nil {
				t.Fatal(err)
			}

			if tt.queued {
				events <- informer.Event[*corev1.Pod]{Type: informer.Added, Object: delayedPod("p", "4", "yes")}
			}
			enabled := "no"
			if tt.matches {
				enabled = "yes"
			}
			events <- informer.Event[*corev1.Pod]{Type: informer.Modified, Object: delayedPod("p", "5", enabled)}
			// the marker is due later than "p", and the only worker plays the due jobs in order
			marker := delayedPod("marker", "1", "yes")
			marker.Annotations["delay"] = "600ms"
			events <- informer.Event[*corev1.Pod]{Type: informer.Added, Object: marker}
			// the events are handled in order, so the ones before the marker are done once it has a job
			eventually(t, "the job of the marker", func() bool { return c.jobs.has("default/marker") })
			eventually(t, "the patch of the marker", func() bool {
				fc.Step(time.Second)
				select {
				case <-markerPatched:
					return true
				default:
					return false
				}
			})

			mut.Lock()
			patch := lastPatch
			mut.Unlock()
			if got := patches.Load(); got != tt.want {
				t.Fatalf("patches = %d, want %d", got, tt.want)
			}
			if !strings.Contains(patch, tt.wantStamp) {
				t.Fatalf("patch %s does not contain %s", patch, tt.wantStamp)
			}
		})
	}
}

func delayedPod(name, resourceVersion, enabled string) *corev1.Pod {
	pod := podObj(name, resourceVersion)
	pod.Labels = map[string]string{"enabled": enabled}
	pod.Annotations = map[string]string{"delay": "300ms"}
	return pod
}

// gate counts the patches or the events that a Stage sends for each name. It holds the first one of "p" until release gets an
// error, or nil to accept it.
type gate struct {
	ctx     context.Context
	mut     sync.Mutex
	calls   map[string]int
	passed  map[string]int
	patch   map[string]string
	release chan error
	// result is what the patches return, with resource version 4.
	result func(name string) runtime.Object
}

func newGate(t *testing.T) *gate {
	t.Helper()
	return &gate{ctx: t.Context(), calls: map[string]int{}, passed: map[string]int{}, patch: map[string]string{}, release: make(chan error, 1)}
}

func (g *gate) pass(name, patch string) error {
	g.mut.Lock()
	g.calls[name]++
	g.patch[name] = patch
	held := name == "p" && g.calls[name] == 1
	g.mut.Unlock()
	if held {
		select {
		case err := <-g.release:
			if err != nil {
				return err
			}
		case <-g.ctx.Done():
			return g.ctx.Err()
		}
	}
	g.mut.Lock()
	g.passed[name]++
	g.mut.Unlock()
	return nil
}

func (g *gate) patches(f *k8stesting.Fake, resource string) {
	f.PrependReactor("patch", resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
		patch := action.(k8stesting.PatchAction)
		return true, g.result(patch.GetName()), g.pass(patch.GetName(), string(patch.GetPatch()))
	})
}

func (g *gate) called(name string) int {
	g.mut.Lock()
	defer g.mut.Unlock()
	return g.calls[name]
}

func (g *gate) lastPatch(name string) string {
	g.mut.Lock()
	defer g.mut.Unlock()
	return g.patch[name]
}

func (g *gate) done(name string) int {
	g.mut.Lock()
	defer g.mut.Unlock()
	return g.passed[name]
}

// gateRecorder sends the events of a Stage through a gate.
type gateRecorder struct{ *gate }

func (r gateRecorder) Event(object runtime.Object, _, _, _ string) {
	_ = r.pass(object.(*corev1.ObjectReference).Name, "")
}
func (gateRecorder) Eventf(runtime.Object, string, string, string, ...any) {}
func (gateRecorder) AnnotatedEventf(runtime.Object, map[string]string, string, string, string, ...any) {
}

var _ record.EventRecorder = gateRecorder{}

type stageJobCase struct {
	name string
	// err is the error of the first patch of "p", and retried tells that the controller would retry it.
	err     error
	retried bool
	// recreate deletes "p" and creates it again, queued sends two events of "q", noWrite uses a Stage that only sends an event, and
	// echo sends the event of the patch itself, to a Stage that matches its own result, and other sends an event of another writer
	// after it.
	recreate, queued, noWrite, echo, other bool
	// want is the number of patches, or events, that "p" gets, or "q" if queued.
	want int
}

// A patch of the mark Stage is in flight when another writer changes the object. The event has no "done" annotation, so
// it matches the Stage again.
var stageJobCases = []stageJobCase{
	{name: "success", want: 1},
	{name: "failure that is not retried", err: apierrors.NewForbidden(corev1.Resource("x"), "p", errors.New("refused")), want: 1},
	// the newer event replaces the retry of the job, so it plays at once and the retry never plays
	{name: "failure that would be retried", err: apierrors.NewServiceUnavailable("unavailable"), retried: true, want: 1},
	{name: "object created again", recreate: true, want: 2},
	{name: "job replaced while queued", queued: true, want: 1},
	{name: "success without a write", noWrite: true, want: 2},
	{name: "event of its own write", echo: true, want: 2},
	{name: "event of its own write, then of another writer", echo: true, other: true, want: 2},
}

// stageJobRace is a controller under test, seen from the outside.
type stageJobRace[T runtime.Object] struct {
	clock  *clocktesting.FakeClock
	events chan<- informer.Event[T]
	hasJob func(key string) bool
	gate   *gate
	newObj func(name, resourceVersion string) T
	key    func(name string) string
}

// barrier sends an object and waits until its Stage is played. One worker plays the jobs in the order of the queue, so the
// jobs that were queued before are done.
func (r stageJobRace[T]) barrier(t *testing.T, name string) {
	t.Helper()
	r.events <- informer.Event[T]{Type: informer.Modified, Object: r.newObj(name, "1")}
	eventually(t, "the Stage of "+name, func() bool { return r.gate.done(name) > 0 })
}

func (r stageJobRace[T]) run(t *testing.T, tc stageJobCase) {
	t.Helper()
	p := r.newObj("p", "1")
	r.events <- informer.Event[T]{Type: informer.Added, Object: p}
	eventually(t, "the first Stage of p", func() bool { return r.gate.called("p") > 0 })

	target := "p"
	switch {
	case tc.recreate:
		r.events <- informer.Event[T]{Type: informer.Deleted, Object: p}
		r.events <- informer.Event[T]{Type: informer.Added, Object: r.newObj("p", "3")}
	case tc.echo:
		r.events <- informer.Event[T]{Type: informer.Modified, Object: r.newObj("p", "4")}
		if tc.other {
			r.events <- informer.Event[T]{Type: informer.Modified, Object: r.newObj("p", "5")}
		}
	case tc.queued:
		target = "q"
		r.events <- informer.Event[T]{Type: informer.Added, Object: r.newObj("q", "1")}
		r.events <- informer.Event[T]{Type: informer.Modified, Object: r.newObj("q", "2")}
	default:
		r.events <- informer.Event[T]{Type: informer.Modified, Object: r.newObj("p", "2")}
	}

	// The events are handled in order, so the ones before "m1" are done once it has a job.
	r.events <- informer.Event[T]{Type: informer.Modified, Object: r.newObj("m1", "1")}
	eventually(t, `the job of "m1"`, func() bool { return r.hasJob(r.key("m1")) })

	r.gate.release <- tc.err
	eventually(t, `the Stage of "m1"`, func() bool { return r.gate.done("m1") > 0 })
	r.barrier(t, "m2")

	if tc.retried {
		// a retry that was not replaced would play after its backoff
		r.clock.Step(time.Minute)
	}
	r.barrier(t, "m3")

	if got := r.gate.done(target); got != tc.want {
		t.Errorf("%d patches or events of %s were accepted, want %d", got, target, tc.want)
	}
	if tc.queued && !strings.Contains(r.gate.lastPatch(target), `"done":"2"`) {
		t.Errorf("the patch of q is %s, want the one made from its newest event (resource version 2)", r.gate.lastPatch(target))
	}
}

func testPods(t *testing.T, fc *clocktesting.FakeClock, cs *fake.Clientset, lc resources.Getter[lifecycle.Lifecycle], rec record.EventRecorder) *PodController {
	t.Helper()
	pods, err := NewPodController(PodControllerConfig{
		Clock:                fc,
		TypedClient:          cs,
		NodeIP:               "10.0.0.1",
		CIDR:                 "10.0.0.1/24",
		Lifecycle:            lc,
		Recorder:             rec,
		NodeGetFunc:          func(string) (*NodeInfo, bool) { return &NodeInfo{}, true },
		PlayStageParallelism: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return pods
}

func testNodes(t *testing.T, fc *clocktesting.FakeClock, cs *fake.Clientset, lc resources.Getter[lifecycle.Lifecycle], rec record.EventRecorder) *NodeController {
	t.Helper()
	nodes, err := NewNodeController(NodeControllerConfig{
		Clock:                fc,
		TypedClient:          cs,
		NodeIP:               "10.0.0.1",
		Lifecycle:            lc,
		Recorder:             rec,
		PlayStageParallelism: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return nodes
}

func testStages(t *testing.T, fc *clocktesting.FakeClock, client *dynamicfake.FakeDynamicClient, lc resources.Getter[lifecycle.Lifecycle], rec record.EventRecorder) *StageController {
	t.Helper()
	stages, err := NewStageController(StageControllerConfig{
		Clock:                fc,
		DynamicClient:        client,
		GVR:                  corev1.SchemeGroupVersion.WithResource("configmaps"),
		Lifecycle:            lc,
		Recorder:             rec,
		PlayStageParallelism: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return stages
}

func (tc stageJobCase) lifecycle(t *testing.T, kind string) resources.Getter[lifecycle.Lifecycle] {
	if tc.noWrite {
		return stageLifecycle(t, seenStage, kind)
	}
	if tc.echo {
		return stageLifecycle(t, tickStage, kind)
	}
	return stageLifecycle(t, markStage, kind)
}

func TestPodControllerEventWhileStageInFlight(t *testing.T) {
	for _, tc := range stageJobCases {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewClientset()
			fc := clocktesting.NewFakeClock(time.Now())
			g := newGate(t)
			g.result = func(name string) runtime.Object { return podObj(name, "4") }
			g.patches(&cs.Fake, "pods")
			pods := testPods(t, fc, cs, tc.lifecycle(t, "Pod"), gateRecorder{g})
			events := make(chan informer.Event[*corev1.Pod])
			if err := pods.Start(t.Context(), events); err != nil {
				t.Fatal(err)
			}
			stageJobRace[*corev1.Pod]{
				clock: fc, events: events, hasJob: pods.jobs.has, gate: g,
				newObj: podObj, key: func(name string) string { return "default/" + name },
			}.run(t, tc)
		})
	}
}

// chainStage matches its own result and asks for the next Stage at once, as node-heartbeat does.
const chainStage = `
apiVersion: kwok.x-k8s.io/v1alpha1
kind: Stage
metadata: {name: chain}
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
          chain: "1"
  immediateNextStage: true
`

// returnNewVersion makes the patches of a resource return the object with a new resource version, as the API server does for a
// patch that changes the object. The tracker of the fake client keeps the version.
func returnNewVersion(f *k8stesting.Fake, resource string, result func() runtime.Object) {
	f.PrependReactor("patch", resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, result(), nil
	})
}

type playable[T any] interface {
	preprocess(ctx context.Context, obj T) error
	playStage(ctx context.Context, lease jobLease, obj T, stage *lifecycle.Stage, stepIndex int) (int, error)
}

// playChain plays the job of obj as a worker would, and preprocesses the result it sends while the job is played. That result
// matches the Stage again, so the next Stage must be scheduled once the job is done.
func playChain[T interface {
	comparable
	runtime.Object
	metav1.Object
}](t *testing.T, c playable[T], jobs *stageJobScheduler[T], events <-chan informer.Event[T], obj T, key string) {
	t.Helper()
	if err := c.preprocess(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	job, lease, ok := jobs.Take(ctx)
	if !ok {
		t.Fatal("the Stage did not match")
	}
	go func() { _, _ = c.playStage(t.Context(), lease, job.Resource, job.Stage, 0) }()
	select {
	case event := <-events:
		if err := c.preprocess(t.Context(), event.Object); err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the job did not send its result")
	}
	jobs.Done(lease, nil)
	if !jobs.has(key) {
		t.Error("the result of the job, which matches the Stage, did not schedule the next Stage")
	}
}

func TestPodControllerStageMatchesItsResult(t *testing.T) {
	obj := podObj("p", "1")
	cs := fake.NewClientset()
	returnNewVersion(&cs.Fake, "pods", func() runtime.Object { return podObj("p", "2") })
	pods := testPods(t, clocktesting.NewFakeClock(time.Now()), cs, stageLifecycle(t, chainStage, "Pod"), nil)
	playChain(t, pods, pods.jobs, pods.preprocessChan, obj, "default/p")
}

func TestNodeControllerEventWhileStageInFlight(t *testing.T) {
	for _, tc := range stageJobCases {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewClientset()
			fc := clocktesting.NewFakeClock(time.Now())
			g := newGate(t)
			g.result = func(name string) runtime.Object { return nodeObj(name, "4") }
			g.patches(&cs.Fake, "nodes")
			nodes := testNodes(t, fc, cs, tc.lifecycle(t, "Node"), gateRecorder{g})
			events := make(chan informer.Event[*corev1.Node])
			if err := nodes.Start(t.Context(), events); err != nil {
				t.Fatal(err)
			}
			stageJobRace[*corev1.Node]{
				clock: fc, events: events, hasJob: nodes.jobs.has, gate: g,
				newObj: nodeObj, key: func(name string) string { return name },
			}.run(t, tc)
		})
	}
}

func TestNodeControllerStageMatchesItsResult(t *testing.T) {
	obj := nodeObj("p", "1")
	cs := fake.NewClientset()
	returnNewVersion(&cs.Fake, "nodes", func() runtime.Object { return nodeObj("p", "2") })
	nodes := testNodes(t, clocktesting.NewFakeClock(time.Now()), cs, stageLifecycle(t, chainStage, "Node"), nil)
	playChain(t, nodes, nodes.jobs, nodes.preprocessChan, obj, "p")
}

func TestStageControllerEventWhileStageInFlight(t *testing.T) {
	for _, tc := range stageJobCases {
		t.Run(tc.name, func(t *testing.T) {
			client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
			fc := clocktesting.NewFakeClock(time.Now())
			g := newGate(t)
			g.result = func(name string) runtime.Object { return configMapObj(name, "4") }
			g.patches(&client.Fake, "configmaps")
			stages := testStages(t, fc, client, tc.lifecycle(t, "ConfigMap"), gateRecorder{g})
			events := make(chan informer.Event[*unstructured.Unstructured])
			if err := stages.Start(t.Context(), events); err != nil {
				t.Fatal(err)
			}
			stageJobRace[*unstructured.Unstructured]{
				clock: fc, events: events, hasJob: stages.jobs.has, gate: g,
				newObj: configMapObj, key: func(name string) string { return "default/" + name },
			}.run(t, tc)
		})
	}
}

func TestStageControllerStageMatchesItsResult(t *testing.T) {
	obj := configMapObj("p", "1")
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	returnNewVersion(&client.Fake, "configmaps", func() runtime.Object { return configMapObj("p", "2") })
	stages := testStages(t, clocktesting.NewFakeClock(time.Now()), client, stageLifecycle(t, chainStage, "ConfigMap"), nil)
	playChain(t, stages, stages.jobs, stages.preprocessChan, obj, "default/p")
}

// After a patch the scheduler keeps the version of our write until the object is deleted. The Deleted event of an object that
// the controller does not manage any more must free it too, or the state of every such object stays for ever.
func TestPodControllerDeleteOfUnmanagedPodFreesItsState(t *testing.T) {
	cs := fake.NewClientset()
	patched := make(chan struct{}, 1)
	cs.PrependReactor("patch", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pod := podObj(a.(k8stesting.PatchAction).GetName(), "3")
		pod.Annotations = map[string]string{"done": "1"}
		select {
		case patched <- struct{}{}:
		default:
		}
		return true, pod, nil
	})
	var managed atomic.Bool
	managed.Store(true)
	pods, err := NewPodController(PodControllerConfig{
		TypedClient:          cs,
		NodeIP:               "10.0.0.1",
		CIDR:                 "10.0.0.1/24",
		Lifecycle:            stageLifecycle(t, markStage, "Pod"),
		NodeGetFunc:          func(string) (*NodeInfo, bool) { return &NodeInfo{}, managed.Load() },
		PlayStageParallelism: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan informer.Event[*corev1.Pod])
	if err := pods.Start(t.Context(), events); err != nil {
		t.Fatal(err)
	}

	pod := podObj("p", "1")
	events <- informer.Event[*corev1.Pod]{Type: informer.Added, Object: pod}
	select {
	case <-patched:
	case <-time.After(10 * time.Second):
		t.Fatal("the Pod was not patched")
	}
	eventually(t, "the job to end and the written version to be kept", func() bool {
		return !pods.jobs.has("default/p") && pods.jobs.size() == 1
	})

	managed.Store(false)
	events <- informer.Event[*corev1.Pod]{Type: informer.Deleted, Object: pod}
	eventually(t, "the state of the deleted Pod to be freed", func() bool { return pods.jobs.size() == 0 })
}

func TestStageControllerDeleteOfDisregardedResourceFreesItsState(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	patched := make(chan struct{}, 1)
	client.PrependReactor("patch", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		cm := configMapObj(a.(k8stesting.PatchAction).GetName(), "3")
		cm.SetAnnotations(map[string]string{"done": "1"})
		select {
		case patched <- struct{}{}:
		default:
		}
		return true, cm, nil
	})
	stages, err := NewStageController(StageControllerConfig{
		Clock:                                 clocktesting.NewFakeClock(time.Now()),
		DynamicClient:                         client,
		GVR:                                   corev1.SchemeGroupVersion.WithResource("configmaps"),
		Lifecycle:                             stageLifecycle(t, markStage, "ConfigMap"),
		DisregardStatusWithAnnotationSelector: "ignore=true",
		PlayStageParallelism:                  1,
	})
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan informer.Event[*unstructured.Unstructured])
	if err := stages.Start(t.Context(), events); err != nil {
		t.Fatal(err)
	}

	events <- informer.Event[*unstructured.Unstructured]{Type: informer.Added, Object: configMapObj("p", "1")}
	select {
	case <-patched:
	case <-time.After(10 * time.Second):
		t.Fatal("the resource was not patched")
	}
	eventually(t, "the job to end and the written version to be kept", func() bool {
		return !stages.jobs.has("default/p") && stages.jobs.size() == 1
	})

	disregarded := configMapObj("p", "4")
	disregarded.SetAnnotations(map[string]string{"ignore": "true"})
	events <- informer.Event[*unstructured.Unstructured]{Type: informer.Deleted, Object: disregarded}
	eventually(t, "the state of the deleted resource to be freed", func() bool { return stages.jobs.size() == 0 })
}

// Step one of a Stage writes and step two fails with an error that is retried. The event of the write of step one comes while the
// job is played and matches the Stage, so it replaces the retry. The Stage is then played again from that event, and step two
// must still run, while step one, which is done already, is skipped.
func TestPodControllerEchoOfPartialWriteStillRunsTheRemainingStep(t *testing.T) {
	cs := fake.NewClientset()
	var ones, twos, twosDone atomic.Int32
	twoStarted, releaseTwo := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseTwo) })
	t.Cleanup(release)
	cs.PrependReactor("patch", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		patch := a.(k8stesting.PatchAction)
		pod := podObj(patch.GetName(), "3")
		switch {
		case strings.Contains(string(patch.GetPatch()), `"one"`):
			ones.Add(1)
			pod.Annotations = map[string]string{"one": "1"}
		case strings.Contains(string(patch.GetPatch()), `"two"`):
			if twos.Add(1) == 1 {
				close(twoStarted)
				<-releaseTwo
				return true, nil, apierrors.NewServiceUnavailable("unavailable")
			}
			twosDone.Add(1)
			pod.ResourceVersion = "5"
			pod.Annotations = map[string]string{"one": "1", "two": "1"}
		}
		return true, pod, nil
	})
	pods := testPods(t, clocktesting.NewFakeClock(time.Now()), cs, stageLifecycle(t, twoStepStage, "Pod"), nil)
	events := make(chan informer.Event[*corev1.Pod])
	if err := pods.Start(t.Context(), events); err != nil {
		t.Fatal(err)
	}

	events <- informer.Event[*corev1.Pod]{Type: informer.Added, Object: podObj("p", "1")}
	select {
	case <-twoStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("step two did not start")
	}
	echo := podObj("p", "3")
	echo.Annotations = map[string]string{"one": "1"}
	events <- informer.Event[*corev1.Pod]{Type: informer.Modified, Object: echo}
	eventually(t, "the echo to wait as the pending event", func() bool { return pods.jobs.pendingOf("default/p") })

	release()
	eventually(t, "step two to be done after the echo", func() bool { return twosDone.Load() == 1 })
	if got := ones.Load(); got != 1 {
		t.Errorf("step one was sent %d times, want 1: it is done already and must be skipped", got)
	}
}

// The node-heartbeat-with-lease Stage that kwok ships matches its own result, with a delay of 10 minutes or more. The event of the
// write of a heartbeat has the version of that write, and it must schedule the next heartbeat.
func TestNodeControllerRealHeartbeatStageKeepsBeating(t *testing.T) {
	fc := clocktesting.NewFakeClock(time.Now())
	cs := fake.NewClientset()
	var beats atomic.Int32
	cs.PrependReactor("patch", "nodes", func(a k8stesting.Action) (bool, runtime.Object, error) {
		beats.Add(1)
		return true, readyNode(a.(k8stesting.PatchAction).GetName(), "4"), nil
	})
	nodes := testNodes(t, fc, cs, parseLifecycle(t, nodeheartbeatwithlease.DefaultNodeHeartbeatWithLease), nil)
	events := make(chan informer.Event[*corev1.Node])
	if err := nodes.Start(t.Context(), events); err != nil {
		t.Fatal(err)
	}

	events <- informer.Event[*corev1.Node]{Type: informer.Added, Object: readyNode("n", "1")}
	eventually(t, "the first heartbeat", func() bool {
		fc.Step(30 * time.Minute)
		return beats.Load() >= 1
	})

	events <- informer.Event[*corev1.Node]{Type: informer.Modified, Object: readyNode("n", "4")}
	eventually(t, "the second heartbeat", func() bool {
		fc.Step(30 * time.Minute)
		return beats.Load() >= 2
	})
}
