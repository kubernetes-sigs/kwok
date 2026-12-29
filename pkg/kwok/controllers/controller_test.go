/*
Copyright 2023 The Kubernetes Authors.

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
	"os"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	nodefast "sigs.k8s.io/kwok/kustomize/stage/node/fast"
	podfast "sigs.k8s.io/kwok/kustomize/stage/pod/fast"
	"sigs.k8s.io/kwok/pkg/apis/internalversion"
	"sigs.k8s.io/kwok/pkg/config"
	"sigs.k8s.io/kwok/pkg/config/resources"
	"sigs.k8s.io/kwok/pkg/log"
	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
	"sigs.k8s.io/kwok/pkg/utils/slices"
	"sigs.k8s.io/kwok/pkg/utils/wait"
)

func TestController(t *testing.T) {
	nodes := []runtime.Object{
		&corev1.Node{
			Name: "node-0",
			Labels: map[string]string{
				"manage-by-kwok": "true",
			},
			Status: corev1.NodeStatus{
				Phase: corev1.NodePending,
			},
		},
		&corev1.Node{
			Name: "node-1",
			Annotations: map[string]string{
				"manage-by-kwok": "true",
			},
			Status: corev1.NodeStatus{
				Phase: corev1.NodePending,
			},
		},
		&corev1.Node{
			Name: "node-2",
			Status: corev1.NodeStatus{
				Phase: corev1.NodePending,
			},
		},
	}

	nodeInit, _ := config.UnmarshalWithType[*internalversion.Stage](nodefast.DefaultNodeInit)
	nodeStages := []*internalversion.Stage{nodeInit}
	podStages, _ := slices.MapWithError([]string{
		podfast.DefaultPodReady,
		podfast.DefaultPodComplete,
		podfast.DefaultPodDelete,
	}, func(s string) (*internalversion.Stage, error) {
		stage, err := config.UnmarshalWithType[*internalversion.Stage](s)
		if err != nil {
			return nil, err
		}
		return stage, nil
	})

	tests := []struct {
		name          string
		conf          Config
		wantNodePhase map[string]corev1.NodePhase
		wantErr       bool
	}{
		{
			name: "node controller test: manage all nodes",
			conf: Config{
				TypedClient:    fake.NewClientset(nodes...),
				ManageAllNodes: true,
				LocalStages: map[internalversion.StageResourceRef][]*internalversion.Stage{
					podRef:  podStages,
					nodeRef: nodeStages,
				},
				CIDR:                      "10.0.0.0/24",
				NodePlayStageParallelism:  1,
				PodPlayStageParallelism:   1,
				PodsOnNodeSyncParallelism: 1,
			},
			wantNodePhase: map[string]corev1.NodePhase{
				"node-0": corev1.NodeRunning,
				"node-1": corev1.NodeRunning,
				"node-2": corev1.NodeRunning,
			},
			wantErr: false,
		},
		{
			name: "node controller test: manage nodes with label selector `manage-by-kwok=true`",
			conf: Config{
				TypedClient:                  fake.NewClientset(nodes...),
				ManageNodesWithLabelSelector: "manage-by-kwok",
				LocalStages: map[internalversion.StageResourceRef][]*internalversion.Stage{
					podRef:  podStages,
					nodeRef: nodeStages,
				},
				CIDR:                      "10.0.0.0/24",
				NodePlayStageParallelism:  1,
				PodPlayStageParallelism:   1,
				PodsOnNodeSyncParallelism: 1,
			},
			wantNodePhase: map[string]corev1.NodePhase{
				"node-0": corev1.NodeRunning,
				"node-1": corev1.NodePending,
				"node-2": corev1.NodePending,
			},
			wantErr: false,
		},
		{
			name: "node controller test: manage nodes with annotation selector `manage-by-kwok=true`",
			conf: Config{
				TypedClient:                       fake.NewClientset(nodes...),
				ManageNodesWithAnnotationSelector: "manage-by-kwok=true",
				LocalStages: map[internalversion.StageResourceRef][]*internalversion.Stage{
					podRef:  podStages,
					nodeRef: nodeStages,
				},
				CIDR:                      "10.0.0.0/24",
				NodePlayStageParallelism:  1,
				PodPlayStageParallelism:   1,
				PodsOnNodeSyncParallelism: 1,
			},
			wantNodePhase: map[string]corev1.NodePhase{
				"node-0": corev1.NodePending,
				"node-1": corev1.NodeRunning,
				"node-2": corev1.NodePending,
			},
			wantErr: false,
		},
		{
			name: "node controller test: manage all nodes in parallel",
			conf: Config{
				TypedClient:    fake.NewClientset(nodes...),
				ManageAllNodes: true,
				LocalStages: map[internalversion.StageResourceRef][]*internalversion.Stage{
					podRef:  podStages,
					nodeRef: nodeStages,
				},
				CIDR:                      "10.0.0.0/24",
				NodePlayStageParallelism:  1,
				PodPlayStageParallelism:   1,
				PodsOnNodeSyncParallelism: 3,
			},
			wantNodePhase: map[string]corev1.NodePhase{
				"node-0": corev1.NodeRunning,
				"node-1": corev1.NodeRunning,
				"node-2": corev1.NodeRunning,
			},
			wantErr: false,
		},
		{
			name: "node controller test: manage all nodes by watch list",
			conf: Config{
				TypedClient:    fake.NewClientset(nodes...),
				ManageAllNodes: true,
				LocalStages: map[internalversion.StageResourceRef][]*internalversion.Stage{
					podRef:  podStages,
					nodeRef: nodeStages,
				},
				CIDR:                          "10.0.0.0/24",
				NodePlayStageParallelism:      1,
				PodPlayStageParallelism:       1,
				PodsOnNodeSyncParallelism:     1,
				EnablePodsOnNodeSyncListPager: false,
			},
			wantNodePhase: map[string]corev1.NodePhase{
				"node-0": corev1.NodeRunning,
				"node-1": corev1.NodeRunning,
				"node-2": corev1.NodeRunning,
			},
			wantErr: false,
		},
		{
			name: "node controller test: manage all nodes by stream watch",
			conf: Config{
				TypedClient:    fake.NewClientset(nodes...),
				ManageAllNodes: true,
				LocalStages: map[internalversion.StageResourceRef][]*internalversion.Stage{
					podRef:  podStages,
					nodeRef: nodeStages,
				},
				CIDR:                            "10.0.0.0/24",
				NodePlayStageParallelism:        1,
				PodPlayStageParallelism:         1,
				PodsOnNodeSyncParallelism:       1,
				EnablePodsOnNodeSyncListPager:   false,
				EnablePodsOnNodeSyncStreamWatch: true,
			},
			wantNodePhase: map[string]corev1.NodePhase{
				"node-0": corev1.NodeRunning,
				"node-1": corev1.NodeRunning,
				"node-2": corev1.NodeRunning,
			},
			wantErr: false,
		},
	}

	baseCtx := context.Background()
	baseCtx = log.NewContext(baseCtx, log.NewLogger(os.Stderr, log.LevelDebug))

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(baseCtx, 10*time.Second)
			t.Cleanup(func() {
				cancel()
				time.Sleep(time.Second)
			})

			ctr, err := NewController(tt.conf)
			if (err != nil) != tt.wantErr {
				t.Fatalf("NewController() error = %v, wantErr %v", err, tt.wantErr)
			}

			if err := ctr.Start(ctx); err != nil {
				t.Fatalf("failed to start nodes controller: %v", err)
			}

			// wait for nodes to be right phase indicated by `tt.wantNodePhase`
			err = wait.Poll(ctx, func(ctx context.Context) (done bool, err error) {
				list, err := ctr.conf.TypedClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
				if err != nil {
					return false, fmt.Errorf("failed to list nodes, err: %w", err)
				}

				for _, node := range list.Items {
					wantNodePhase := tt.wantNodePhase[node.Name]
					if node.Status.Phase != wantNodePhase {
						return false, fmt.Errorf("node %s phase is %s, want %s", node.Name, node.Status.Phase, wantNodePhase)
					}
				}
				return true, nil
			}, wait.WithContinueOnError(5))
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestControllerStartWithPods starts the controller when a pod is on a node already.
// The pod controller reads the node controller while the node stage can still be starting.
// The race detector reports this if the two are not synchronized.
func TestControllerStartWithPods(t *testing.T) {
	nodeInit, err := config.UnmarshalWithType[*internalversion.Stage](nodefast.DefaultNodeInit)
	if err != nil {
		t.Fatal(err)
	}
	podReady, err := config.UnmarshalWithType[*internalversion.Stage](podfast.DefaultPodReady)
	if err != nil {
		t.Fatal(err)
	}

	for range 20 {
		client := fake.NewClientset(
			&corev1.Node{Name: "node-0"},
			&corev1.Pod{
				Name: "pod-0", Namespace: "default",
				Spec:   corev1.PodSpec{NodeName: "node-0", Containers: []corev1.Container{{Name: "app", Image: "nginx"}}},
				Status: corev1.PodStatus{Phase: corev1.PodPending},
			},
		)
		ctr, err := NewController(Config{
			TypedClient:    client,
			ManageAllNodes: true,
			LocalStages: map[internalversion.StageResourceRef][]*internalversion.Stage{
				podRef:  {podReady},
				nodeRef: {nodeInit},
			},
			CIDR:                      "10.0.0.0/24",
			NodePlayStageParallelism:  1,
			PodPlayStageParallelism:   1,
			PodsOnNodeSyncParallelism: 1,
		})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		if err := ctr.Start(ctx); err != nil {
			t.Fatal(err)
		}
		err = wait.Poll(ctx, func(ctx context.Context) (bool, error) {
			pod, err := client.CoreV1().Pods("default").Get(ctx, "pod-0", metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			return pod.Status.Phase == corev1.PodRunning, nil
		}, wait.WithInterval(10*time.Millisecond), wait.WithImmediate())
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestControllerPodStageBeforeNodeStage starts the pod controller first,
// while another instance holds the lease of the node.
// The pod controller must leave the pods of that node alone.
func TestControllerPodStageBeforeNodeStage(t *testing.T) {
	nodeInit, err := config.UnmarshalWithType[*internalversion.Stage](nodefast.DefaultNodeInit)
	if err != nil {
		t.Fatal(err)
	}
	podReady, err := config.UnmarshalWithType[*internalversion.Stage](podfast.DefaultPodReady)
	if err != nil {
		t.Fatal(err)
	}

	holder := "other"
	duration := int32(40)
	renewTime := metav1.NewMicroTime(time.Now())
	client := fake.NewClientset(
		&corev1.Node{Name: "node-0"},
		&coordinationv1.Lease{
			Name: "node-0", Namespace: corev1.NamespaceNodeLease,
			Spec: coordinationv1.LeaseSpec{
				HolderIdentity:       &holder,
				LeaseDurationSeconds: &duration,
				RenewTime:            &renewTime,
			},
		},
	)
	ctr, err := NewController(Config{
		TypedClient:               client,
		ManageAllNodes:            true,
		CIDR:                      "10.0.0.0/24",
		ID:                        "self",
		NodeLeaseDurationSeconds:  40,
		NodeLeaseParallelism:      1,
		NodePlayStageParallelism:  1,
		PodPlayStageParallelism:   1,
		PodsOnNodeSyncParallelism: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := ctr.init(ctx); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []struct {
		ref   internalversion.StageResourceRef
		stage *internalversion.Stage
	}{{podRef, podReady}, {nodeRef, nodeInit}} {
		lc, err := lifecycle.NewLifecycle([]*internalversion.Stage{stage.stage})
		if err != nil {
			t.Fatal(err)
		}
		if err := ctr.startStageController(ctx, stage.ref, resources.NewStaticGetter(lc)); err != nil {
			t.Fatal(err)
		}
	}

	err = wait.Poll(ctx, func(context.Context) (bool, error) {
		return len(ctr.ListNodes()) != 0, nil
	}, wait.WithInterval(10*time.Millisecond), wait.WithImmediate())
	if err != nil {
		t.Fatal(err)
	}

	// Create the pod after the node is known, so the pod controller does not skip it for that.
	_, err = client.CoreV1().Pods("default").Create(ctx, &corev1.Pod{
		Name: "pod-0", Namespace: "default",
		Spec:   corev1.PodSpec{NodeName: "node-0", Containers: []corev1.Container{{Name: "app", Image: "nginx"}}},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(time.Second)
	pod, err := client.CoreV1().Pods("default").Get(ctx, "pod-0", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if pod.Status.Phase != corev1.PodPending {
		t.Fatalf("pod phase = %s, want %s", pod.Status.Phase, corev1.PodPending)
	}
}
