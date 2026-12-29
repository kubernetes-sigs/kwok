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

	utilspath "sigs.k8s.io/kwok/pkg/utils/path"
	"sigs.k8s.io/kwok/test/e2e/benchcmp"
)

// stepTimeout only catches a hang. The time of a step is compared with the base revision.
const stepTimeout = 5 * time.Minute

var (
	// pollInterval is how often a step logs its count.
	pollInterval = time.Second
	// stallWindow is how long a step may go without getting closer to its goal.
	stallWindow = 10 * time.Second
)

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
func runStep(ctx context.Context, t *testing.T, cs kubernetes.Interface, tgt target, want int, newProducer func(ctx context.Context) producer) (time.Duration, error) {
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

// benchStep returns an Assess function that runs one benchmark step and records its result.
func benchStep(tgt target, want int, newProducer func(ctx context.Context) *exec.Cmd) features.Func {
	return func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		ctx0, cancel := context.WithTimeout(ctx, stepTimeout)
		defer cancel()

		elapsed, err := func() (time.Duration, error) {
			restConfig := rest.CopyConfig(c.Client().RESTConfig())
			restConfig.ContentType = runtime.ContentTypeProtobuf
			restConfig.AcceptContentTypes = runtime.ContentTypeProtobuf + "," + runtime.ContentTypeJSON
			cs, err := kubernetes.NewForConfig(restConfig)
			if err != nil {
				return 0, err
			}
			return runStep(ctx0, t, cs, tgt, want, func(ctx context.Context) producer { return newProducer(ctx) })
		}()
		result := benchcmp.Result{Step: utilspath.Base(t.Name()), Seconds: elapsed.Seconds(), OK: err == nil}
		if recordErr := benchcmp.Append(os.Getenv(benchcmp.ResultFileEnv), result); recordErr != nil {
			t.Logf("failed to record the result: %v", recordErr)
		}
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

// The number of Nodes and Pods that the benchmark creates.
const (
	benchNodes = 5000
	benchPods  = 10000
)

// benchmarkCase defines the steps of the benchmark. The cases differ in the commands that create and delete the objects.
func benchmarkCase(createNodes, createPods, deletePods func(ctx context.Context) *exec.Cmd) *features.FeatureBuilder {
	return features.New("Benchmark Hack").
		Assess("Create nodes", benchStep(nodeTarget, benchNodes, createNodes)).
		Assess("Create pods", benchStep(podTarget, benchPods, createPods)).
		Assess("Delete pods", benchStep(podTarget, 0, deletePods))
}

// CaseBenchmark defines a feature test suite for benchmarking the performance of a KWOK cluster.
func CaseBenchmark(kwokctlPath, clusterName string) *features.FeatureBuilder {
	return benchmarkCase(
		func(ctx context.Context) *exec.Cmd {
			return scaleCmd(ctx, kwokctlPath, clusterName, "node", "fake-node", benchNodes)
		},
		func(ctx context.Context) *exec.Cmd {
			return scaleCmd(ctx, kwokctlPath, clusterName, "pod", "fake-pod", benchPods, fmt.Sprintf(".nodeName=%q", "fake-node-000000"))
		},
		func(ctx context.Context) *exec.Cmd {
			return scaleCmd(ctx, kwokctlPath, clusterName, "pod", "fake-pod", 0)
		},
	)
}
