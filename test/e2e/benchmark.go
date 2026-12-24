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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilwait "k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

const pollInterval = time.Second

// stepLimits are the limits of one step. The step fails after timeout, and when more than gap
// objects are waiting for more than tolerance polls (no gap check when gap is 0).
type stepLimits struct {
	timeout   time.Duration
	gap       int
	tolerance int
}

// counter lists a resource and returns how many objects match the step goal and how many exist.
type counter func(ctx context.Context, r *resources.Resources) (got, total int, err error)

func readyNodes(nodes []corev1.Node) int {
	got := 0
	for i := range nodes {
		for _, cond := range nodes[i].Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
				got++
				break
			}
		}
	}
	return got
}

func runningPods(pods []corev1.Pod) int {
	got := 0
	for i := range pods {
		if pods[i].Status.Phase == corev1.PodRunning {
			got++
		}
	}
	return got
}

func countReadyNodes(ctx context.Context, r *resources.Resources) (int, int, error) {
	var list corev1.NodeList
	if err := r.List(ctx, &list); err != nil {
		return 0, 0, err
	}
	return readyNodes(list.Items), len(list.Items), nil
}

func countRunningPods(ctx context.Context, r *resources.Resources) (int, int, error) {
	var list corev1.PodList
	if err := r.WithNamespace(metav1.NamespaceDefault).List(ctx, &list); err != nil {
		return 0, 0, err
	}
	return runningPods(list.Items), len(list.Items), nil
}

// runStep starts the producer, then polls the cluster until exactly want objects match the goal,
// and the producer has exited successfully. It logs the time the step took.
func runStep(ctx context.Context, t *testing.T, cfg *envconf.Config, count counter, want int, limits stepLimits, producer *exec.Cmd) error {
	restConfig := rest.CopyConfig(cfg.Client().RESTConfig())
	restConfig.ContentType = runtime.ContentTypeProtobuf
	restConfig.AcceptContentTypes = runtime.ContentTypeProtobuf + "," + runtime.ContentTypeJSON
	r, err := resources.New(restConfig)
	if err != nil {
		return err
	}

	start := time.Now()
	if err := producer.Start(); err != nil {
		return err
	}
	producerDone := make(chan error, 1)
	go func() {
		producerDone <- producer.Wait()
	}()
	producerExited := false
	var listErr error

	err = utilwait.PollUntilContextCancel(ctx, pollInterval, true, func(ctx context.Context) (bool, error) {
		if !producerExited {
			select {
			case err := <-producerDone:
				if err != nil {
					return false, fmt.Errorf("producer failed: %w", err)
				}
				producerExited = true
			default:
			}
		}

		got, total, err := count(ctx, r)
		if err != nil {
			listErr = err
			t.Logf("list failed, retrying: %v", err)
			return false, nil
		}
		listErr = nil
		t.Logf("%d/%d => %d, %v", got, total, want, time.Since(start))
		if limits.gap != 0 && got != 0 && total-got > limits.gap {
			if limits.tolerance <= 0 {
				return false, fmt.Errorf("gap too large, actual: %d, expected: %d", total-got, limits.gap)
			}
			t.Logf("gap too large, actual: %d, expected: %d, retrying...", total-got, limits.gap)
			limits.tolerance--
		}
		return producerExited && got == want && total == want, nil
	})
	if err != nil {
		return errors.Join(err, listErr)
	}
	t.Logf("took %v", time.Since(start))
	return nil
}

// benchStep returns an Assess function that runs one benchmark step within its limits.
func benchStep(count counter, want int, limits stepLimits, newProducer func(ctx context.Context) *exec.Cmd) features.Func {
	return func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		ctx0, cancel := context.WithTimeout(ctx, limits.timeout)
		defer cancel()

		if err := runStep(ctx0, t, c, count, want, limits, newProducer(ctx0)); err != nil {
			t.Fatal(err)
		}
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
		Assess("Create nodes", benchStep(countReadyNodes, 5000, stepLimits{60 * time.Second, 5, 5}, func(ctx context.Context) *exec.Cmd {
			return scaleCmd(ctx, kwokctlPath, clusterName, "node", "fake-node", 5000)
		})).
		Assess("Create pods", benchStep(countRunningPods, 10000, stepLimits{60 * time.Second, 5, 5}, func(ctx context.Context) *exec.Cmd {
			return scaleCmd(ctx, kwokctlPath, clusterName, "pod", "fake-pod", 10000, fmt.Sprintf(".nodeName=%q", "fake-node-000000"))
		})).
		Assess("Delete pods", benchStep(countRunningPods, 0, stepLimits{timeout: 90 * time.Second}, func(ctx context.Context) *exec.Cmd {
			return scaleCmd(ctx, kwokctlPath, clusterName, "pod", "fake-pod", 0)
		}))
}
