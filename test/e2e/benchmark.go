/*
Copyright 2024 The Kubernetes Authors.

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
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

var (
	// pollInterval is how often a step logs its count and checks its limits.
	pollInterval = time.Second
	// stallWindow is how long a step may go without getting closer to its goal.
	stallWindow = 10 * time.Second
)

// stepLimits are the limits of one step. The step fails after timeout, and when more than gap
// objects are waiting for more than tolerance polls (no gap check when gap is 0).
type stepLimits struct {
	timeout   time.Duration
	gap       int
	tolerance int
}

// producer is the command that creates or deletes the objects of a step.
type producer interface {
	Start() error
	Wait() error
}

// tracker counts the objects that are ready and the objects that exist.
type tracker struct {
	mu      sync.Mutex
	ready   map[string]bool
	got     int
	changed chan struct{}
}

func newTracker() *tracker {
	return &tracker{ready: map[string]bool{}, changed: make(chan struct{}, 1)}
}

func (tr *tracker) set(key string, ready bool) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.ready[key] {
		tr.got--
	}
	tr.ready[key] = ready
	if ready {
		tr.got++
	}
	tr.notify()
}

func (tr *tracker) remove(key string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.ready[key] {
		tr.got--
	}
	delete(tr.ready, key)
	tr.notify()
}

func (tr *tracker) notify() {
	select {
	case tr.changed <- struct{}{}:
	default:
	}
}

// counts returns how many objects are ready and how many exist.
func (tr *tracker) counts() (got, total int) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.got, len(tr.ready)
}

func (tr *tracker) handler(ready func(obj any) bool) cache.ResourceEventHandler {
	update := func(obj any) {
		if key, err := cache.MetaNamespaceKeyFunc(obj); err == nil {
			tr.set(key, ready(obj))
		}
	}
	return cache.ResourceEventHandlerFuncs{
		AddFunc:    update,
		UpdateFunc: func(_, obj any) { update(obj) },
		DeleteFunc: func(obj any) {
			if key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj); err == nil {
				tr.remove(key)
			}
		},
	}
}

// target is the kind of object that a step counts and what makes one ready.
type target struct {
	newInformer func(cs kubernetes.Interface) cache.SharedIndexInformer
	ready       func(obj any) bool
}

func nodeReady(node *corev1.Node) bool {
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

func podRunning(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodRunning
}

var nodeTarget = target{
	newInformer: func(cs kubernetes.Interface) cache.SharedIndexInformer {
		return informers.NewSharedInformerFactory(cs, 0).Core().V1().Nodes().Informer()
	},
	ready: func(obj any) bool {
		node, ok := obj.(*corev1.Node)
		return ok && nodeReady(node)
	},
}

var podTarget = target{
	newInformer: func(cs kubernetes.Interface) cache.SharedIndexInformer {
		return informers.NewSharedInformerFactoryWithOptions(cs, 0, informers.WithNamespace(metav1.NamespaceDefault)).Core().V1().Pods().Informer()
	},
	ready: func(obj any) bool {
		pod, ok := obj.(*corev1.Pod)
		return ok && podRunning(pod)
	},
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// runStep watches the objects, then starts the producer. It returns when exactly want objects are
// ready, no other object exists and the producer has exited successfully, and it returns the time
// that took. It fails when the producer fails, when the count has not got closer to want for
// stallWindow, or when ctx ends.
func runStep(ctx context.Context, t *testing.T, cs kubernetes.Interface, tgt target, want int, limits stepLimits, newProducer func(ctx context.Context) producer) (time.Duration, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	tr := newTracker()
	informer := tgt.newInformer(cs)
	registration, err := informer.AddEventHandler(tr.handler(tgt.ready))
	if err != nil {
		return 0, err
	}
	go informer.RunWithContext(ctx)
	if !cache.WaitForCacheSync(ctx.Done(), registration.HasSynced) {
		return 0, fmt.Errorf("the objects were not listed: %w", ctx.Err())
	}

	prod := newProducer(ctx)
	start := time.Now()
	if err := prod.Start(); err != nil {
		return 0, err
	}
	producerDone := make(chan error, 1)
	go func() {
		producerDone <- prod.Wait()
	}()
	producerExited := false

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	ticked := false
	closest := -1
	lastProgress := start
	for {
		got, total := tr.counts()
		distance := abs(want-got) + abs(want-total)
		if closest < 0 || distance < closest {
			closest = distance
			lastProgress = time.Now()
		}
		if producerExited && distance == 0 {
			return time.Since(start), nil
		}
		if ticked {
			ticked = false
			t.Logf("%d/%d => %d, %v", got, total, want, time.Since(start))
			if limits.gap != 0 && got != 0 && total-got > limits.gap {
				if limits.tolerance <= 0 {
					return time.Since(start), fmt.Errorf("gap too large, actual: %d, expected: %d", total-got, limits.gap)
				}
				t.Logf("gap too large, actual: %d, expected: %d, retrying...", total-got, limits.gap)
				limits.tolerance--
			}
			if distance != 0 && time.Since(lastProgress) >= stallWindow {
				return time.Since(start), fmt.Errorf("stalled at %d/%d => %d, no progress for %v", got, total, want, time.Since(lastProgress).Round(time.Second))
			}
		}

		select {
		case <-ctx.Done():
			if !producerExited {
				return time.Since(start), fmt.Errorf("%d/%d => %d, the producer is still running: %w", got, total, want, ctx.Err())
			}
			return time.Since(start), fmt.Errorf("%d/%d => %d: %w", got, total, want, ctx.Err())
		case err := <-producerDone:
			if err != nil {
				return time.Since(start), fmt.Errorf("producer failed: %w", err)
			}
			producerExited = true
		case <-tr.changed:
		case <-ticker.C:
			ticked = true
		}
	}
}

// benchStep returns an Assess function that runs one benchmark step within its limits.
func benchStep(tgt target, want int, limits stepLimits, newProducer func(ctx context.Context) *exec.Cmd) features.Func {
	return func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		ctx0, cancel := context.WithTimeout(ctx, limits.timeout)
		defer cancel()

		restConfig := rest.CopyConfig(c.Client().RESTConfig())
		restConfig.ContentType = runtime.ContentTypeProtobuf
		restConfig.AcceptContentTypes = runtime.ContentTypeProtobuf + "," + runtime.ContentTypeJSON
		cs, err := kubernetes.NewForConfig(restConfig)
		if err != nil {
			t.Fatal(err)
		}

		elapsed, err := runStep(ctx0, t, cs, tgt, want, limits, func(ctx context.Context) producer { return newProducer(ctx) })
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("took %v", elapsed)
		return ctx
	}
}

func scaleCmd(ctx context.Context, kwokctlPath, name, kind, prefix string, replicas int, params ...string) *exec.Cmd {
	args := []string{"--name", name, "scale", kind, prefix, "--replicas", strconv.Itoa(replicas)}
	for _, p := range params {
		args = append(args, "--param", p)
	}
	cmd := exec.CommandContext(ctx, kwokctlPath, args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return cmd
}

// CaseBenchmark defines a feature test suite for benchmarking the performance of a KWOK cluster.
func CaseBenchmark(kwokctlPath, clusterName string) *features.FeatureBuilder {
	return features.New("Benchmark Hack").
		Assess("Create nodes", benchStep(nodeTarget, 5000, stepLimits{60 * time.Second, 5, 5}, func(ctx context.Context) *exec.Cmd {
			return scaleCmd(ctx, kwokctlPath, clusterName, "node", "fake-node", 5000)
		})).
		Assess("Create pods", benchStep(podTarget, 10000, stepLimits{60 * time.Second, 5, 5}, func(ctx context.Context) *exec.Cmd {
			return scaleCmd(ctx, kwokctlPath, clusterName, "pod", "fake-pod", 10000, fmt.Sprintf(".nodeName=%q", "fake-node-000000"))
		})).
		Assess("Delete pods", benchStep(podTarget, 0, stepLimits{timeout: 90 * time.Second}, func(ctx context.Context) *exec.Cmd {
			return scaleCmd(ctx, kwokctlPath, clusterName, "pod", "fake-pod", 0)
		}))
}
