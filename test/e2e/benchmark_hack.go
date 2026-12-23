/*
Copyright 2025 The Kubernetes Authors.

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
	"io"
	"os/exec"
	"time"

	"sigs.k8s.io/e2e-framework/pkg/features"
)

func readerPodYaml(start, end int) io.Reader {
	r, w := io.Pipe()
	go func() {
		defer func() {
			_ = w.Close()
		}()
		for ; start < end; start++ {
			_, _ = fmt.Fprintf(w, podYaml, start, start)
		}
	}()
	return r
}

var podYaml = `
apiVersion: v1
kind: Pod
metadata:
  name: fake-pod-%06d
  namespace: default
  uid: 00000000-0000-0000-0001-%012d
spec:
  containers:
  - image: busybox
    name: container-0
  nodeName: fake-node-000000
status:
  phase: Pending
---
`

func readerPodDeleteYaml(start, end int) io.Reader {
	r, w := io.Pipe()
	go func() {
		now := time.Now().UTC().Format(time.RFC3339)
		defer func() {
			_ = w.Close()
		}()
		for ; start < end; start++ {
			_, _ = fmt.Fprintf(w, podDeleteYaml, start, start, now)
		}
	}()
	return r
}

var podDeleteYaml = `
apiVersion: v1
kind: Pod
metadata:
  name: fake-pod-%06d
  namespace: default
  uid: 00000000-0000-0000-0001-%012d
  deletionTimestamp: %s
spec:
  containers:
  - image: busybox
    name: container-0
  nodeName: fake-node-000000
---
`

func readerNodeYaml(start, end int) io.Reader {
	r, w := io.Pipe()
	go func() {
		defer func() {
			_ = w.Close()
		}()
		for ; start < end; start++ {
			_, _ = fmt.Fprintf(w, nodeYaml, start, start)
		}
	}()
	return r
}

var nodeYaml = `
apiVersion: v1
kind: Node
metadata:
  annotations:
    kwok.x-k8s.io/node: fake
    node.alpha.kubernetes.io/ttl: "0"
  labels:
    beta.kubernetes.io/arch: amd64
    beta.kubernetes.io/os: linux
    kubernetes.io/arch: amd64
    kubernetes.io/os: linux
    kubernetes.io/role: agent
    node-role.kubernetes.io/agent: ""
    type: kwok
  name: fake-node-%06d
  uid: 00000000-1000-0000-0000-%012d
status:
  allocatable:
    cpu: "32"
    memory: 256Gi
    pods: "110"
  capacity:
    cpu: "32"
    memory: 256Gi
    pods: "110"
---
`

// putCmd returns a kectl put command that reads the objects from stdin.
func putCmd(ctx context.Context, kwokctlPath, name string, stdin io.Reader) *exec.Cmd {
	cmd := exec.CommandContext(ctx, kwokctlPath, "--name", name, "kectl", "put", "--path", "-")
	cmd.Stdin = stdin
	return cmd
}

// CaseBenchmarkWithHack defines a feature test suite for benchmarking the performance of a KWOK cluster
// using the hack command for faster resource creation.
func CaseBenchmarkWithHack(kwokctlPath, clusterName string) *features.FeatureBuilder {
	return features.New("Benchmark Hack").
		Assess("Create nodes", benchStep(countReadyNodes, 5000, stepLimits{20 * time.Second, 100, 20}, func(ctx context.Context) *exec.Cmd {
			return putCmd(ctx, kwokctlPath, clusterName, readerNodeYaml(0, 5000))
		})).
		Assess("Create pods", benchStep(countRunningPods, 10000, stepLimits{20 * time.Second, 100, 20}, func(ctx context.Context) *exec.Cmd {
			return putCmd(ctx, kwokctlPath, clusterName, readerPodYaml(0, 10000))
		})).
		Assess("Delete pods", benchStep(countRunningPods, 0, stepLimits{timeout: 30 * time.Second}, func(ctx context.Context) *exec.Cmd {
			return putCmd(ctx, kwokctlPath, clusterName, readerPodDeleteYaml(0, 10000))
		}))
}
