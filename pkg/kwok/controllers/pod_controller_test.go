/*
Copyright 2022 The Kubernetes Authors.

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
	"fmt"
	"net"
	"os"
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	podfast "sigs.k8s.io/kwok/kustomize/stage/pod/fast"
	"sigs.k8s.io/kwok/pkg/apis/internalversion"
	"sigs.k8s.io/kwok/pkg/config"
	"sigs.k8s.io/kwok/pkg/config/resources"
	"sigs.k8s.io/kwok/pkg/log"
	"sigs.k8s.io/kwok/pkg/utils/informer"
	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
	utilsnet "sigs.k8s.io/kwok/pkg/utils/net"
	"sigs.k8s.io/kwok/pkg/utils/slices"
	"sigs.k8s.io/kwok/pkg/utils/wait"
)

const (
	defaultNodeIP  = "10.0.0.1"
	defaultPodCIDR = "10.100.0.0/24"

	secondNodeIP  = "172.0.0.1"
	secondPodCIDR = "172.100.0.0/24"
)

func TestPodController(t *testing.T) {
	clientset := fake.NewClientset(
		&corev1.Node{
			Name:              "node0",
			CreationTimestamp: metav1.Now(),
		},
		&corev1.Node{
			Name:              "node1",
			CreationTimestamp: metav1.Now(),
			Spec: corev1.NodeSpec{
				PodCIDR: secondPodCIDR,
			},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{
					{
						Type:    corev1.NodeInternalIP,
						Address: secondNodeIP,
					},
				},
			},
		},
		&corev1.Pod{
			Name:              "pod0",
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
					},
				},
				NodeName: "node0",
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
			},
		},
		&corev1.Pod{
			Name:              "xxxx",
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
					},
				},
				NodeName: "xxxx",
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
			},
		},
		&corev1.Pod{
			Name:              "pod-with-host-network",
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
			Spec: corev1.PodSpec{
				HostNetwork: true,
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
					},
				},
				NodeName: "node0",
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
			},
		},
		&corev1.Pod{
			Name:              "pod-with-node1",
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
					},
				},
				NodeName: "node1",
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
			},
		},
	)

	wantHostIPFunc := func(node corev1.Node) string {
		nodeIP := defaultNodeIP
		for _, addr := range node.Status.Addresses {
			if addr.Type == corev1.NodeInternalIP {
				nodeIP = addr.Address
				break
			}
		}
		return nodeIP
	}

	wantPodCIDRFunc := func(node corev1.Node) string {
		podCIDR := defaultPodCIDR
		if node.Spec.PodCIDR != "" {
			podCIDR = node.Spec.PodCIDR
		}
		return podCIDR
	}
	nodeGetFunc := func(nodeName string) (*NodeInfo, bool) {
		_, err := clientset.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
		if err != nil {
			return nil, false
		}

		nodeInfo := &NodeInfo{}
		return nodeInfo, true
	}

	podStages, _ := slices.MapWithError([]string{
		podfast.DefaultPodReady,
		podfast.DefaultPodComplete,
		podfast.DefaultPodDelete,
	}, config.UnmarshalWithType[*internalversion.Stage, string])

	ctx := context.Background()
	ctx = log.NewContext(ctx, log.NewLogger(os.Stderr, log.LevelDebug))
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	t.Cleanup(func() {
		cancel()
		time.Sleep(time.Second)
	})

	nodeCh := make(chan informer.Event[*corev1.Node], 1)
	nodesCli := clientset.CoreV1().Nodes()
	nodesInformer := informer.NewInformer[*corev1.Node, *corev1.NodeList](nodesCli)
	nodeCache, err := nodesInformer.WatchWithCache(ctx, informer.Option{}, nodeCh)
	if err != nil {
		t.Fatal(fmt.Errorf("failed to watch nodes: %w", err))
	}

	// Wait for node cache to sync
	err = wait.Poll(ctx, func(ctx context.Context) (done bool, err error) {
		_, ok := nodeCache.Get("node0")
		if !ok {
			return false, nil
		}
		_, ok = nodeCache.Get("node1")
		if !ok {
			return false, nil
		}
		return true, nil
	}, wait.WithContinueOnError(5))
	if err != nil {
		t.Fatal(fmt.Errorf("failed to wait for node cache sync: %w", err))
	}

	lc, _ := lifecycle.NewLifecycle(podStages)
	annotationSelector, _ := labels.Parse("fake=custom")
	pods, err := NewPodController(PodControllerConfig{
		TypedClient:                           clientset,
		NodeCacheGetter:                       nodeCache,
		NodeIP:                                defaultNodeIP,
		CIDR:                                  defaultPodCIDR,
		DisregardStatusWithAnnotationSelector: annotationSelector.String(),
		Lifecycle:                             resources.NewStaticGetter(lc),
		NodeGetFunc:                           nodeGetFunc,
		PlayStageParallelism:                  2,
	})
	if err != nil {
		t.Fatal(fmt.Errorf("new pods controller error: %w", err))
	}

	podsCh := make(chan informer.Event[*corev1.Pod], 1)
	podsCli := clientset.CoreV1().Pods(corev1.NamespaceAll)
	podsInformer := informer.NewInformer[*corev1.Pod, *corev1.PodList](podsCli)
	err = podsInformer.Watch(ctx, informer.Option{
		FieldSelector: fields.OneTermNotEqualSelector("spec.nodeName", "").String(),
	}, podsCh)
	if err != nil {
		t.Fatal(fmt.Errorf("watch pods error: %w", err))
	}

	err = pods.Start(ctx, podsCh)
	if err != nil {
		t.Fatal(fmt.Errorf("start pods controller error: %w", err))
	}

	listNodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(fmt.Errorf("list nodes error: %w", err))
	}
	for _, node := range listNodes.Items {
		if _, ok := nodeGetFunc(node.Name); ok {
			wantPodCIRD := wantPodCIDRFunc(node)
			wantHostIP := wantHostIPFunc(node)

			if node.Spec.PodCIDR != "" {
				if node.Spec.PodCIDR != wantPodCIRD {
					t.Fatal(fmt.Errorf("want node %s podCIDR=%s, got %s", node.Name, node.Spec.PodCIDR, wantPodCIRD))
				}
			} else {
				if defaultPodCIDR != wantPodCIRD {
					t.Fatal(fmt.Errorf("want node %s podCIDR=%s, got %s", node.Name, defaultPodCIDR, wantPodCIRD))
				}
			}

			if len(node.Status.Addresses) != 0 {
				if node.Status.Addresses[0].Address != wantHostIP {
					t.Fatal(fmt.Errorf("want node %s address=%s, got %s", node.Name, node.Status.Addresses[0].Address, wantHostIP))
				}
			} else {
				if defaultNodeIP != wantHostIP {
					t.Fatal(fmt.Errorf("want node %s address=%s, got %s", node.Name, defaultNodeIP, wantHostIP))
				}
			}
		}
	}

	time.Sleep(1 * time.Second)
	_, err = clientset.CoreV1().Pods("default").Create(ctx, &corev1.Pod{
		Name:              "pod1",
		Namespace:         "default",
		CreationTimestamp: metav1.Now(),
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "1",
					Image: "test-image",
				},
			},
			NodeName: "node0",
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(fmt.Errorf("create pod1 error: %w", err))
	}

	var list *corev1.PodList
	err = wait.Poll(ctx, func(ctx context.Context) (done bool, err error) {
		list, err = clientset.CoreV1().Pods("default").List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, fmt.Errorf("list pods error: %w", err)
		}
		if len(list.Items) != 5 {
			return false, fmt.Errorf("want 5 pods, got %d", len(list.Items))
		}

		for index, pod := range list.Items {
			if _, ok := nodeGetFunc(pod.Spec.NodeName); ok {
				if pod.Status.Phase != corev1.PodRunning {
					return false, fmt.Errorf("want pod %s phase is running, got %s", pod.Name, pod.Status.Phase)
				}

				node, err := clientset.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
				if err != nil {
					return false, fmt.Errorf("get node %s error: %w", pod.Spec.NodeName, err)
				}

				if pods.need(&list.Items[index]) {
					wantHostIP := wantHostIPFunc(*node)
					wantPodCIRD := wantPodCIDRFunc(*node)
					if pod.Status.HostIP != wantHostIP {
						return false, fmt.Errorf("want pod %s hostIP=%s, got %s", pod.Name, wantHostIP, pod.Status.HostIP)
					}
					if pod.Spec.HostNetwork {
						if pod.Status.PodIP != wantHostIP {
							return false, fmt.Errorf("want pod %s podIP=%s, got %s", pod.Name, wantHostIP, pod.Status.PodIP)
						}
					} else {
						cidr, _ := utilsnet.ParseCIDR(wantPodCIRD)
						if !cidr.Contains(net.ParseIP(pod.Status.PodIP)) {
							return false, fmt.Errorf("want pod %s podIP=%s in %s, got not", pod.Name, pod.Status.PodIP, wantPodCIRD)
						}
					}
				}
			} else if pod.Status.Phase == corev1.PodRunning {
				return false, fmt.Errorf("want pod %s phase is not running, got %s", pod.Name, pod.Status.Phase)
			}
		}
		return true, nil
	}, wait.WithContinueOnError(5))
	if err != nil {
		t.Fatal(err)
	}

	pod1, err := clientset.CoreV1().Pods("default").Get(ctx, "pod1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(fmt.Errorf("get pod1 error: %w", err))
	}
	pod1.Annotations = map[string]string{
		"fake": "custom",
	}
	pod1.Status.Reason = "custom"
	_, err = clientset.CoreV1().Pods("default").Update(ctx, pod1, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(fmt.Errorf("update pod1 error: %w", err))
	}

	pod1, err = clientset.CoreV1().Pods("default").Get(ctx, "pod1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(fmt.Errorf("get pod1 error: %w", err))
	}
	if pod1.Status.Reason != "custom" {
		t.Fatal(fmt.Errorf("pod1 status reason not custom"))
	}

	pod, ok := slices.Find(list.Items, func(pod corev1.Pod) bool {
		return pod.Name == "pod0"
	})
	if !ok {
		t.Fatal(fmt.Errorf("not found pod0"))
	}
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	_, err = clientset.CoreV1().Pods("default").Update(ctx, &pod, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(fmt.Errorf("delete pod error: %w", err))
	}

	err = wait.Poll(ctx, func(ctx context.Context) (done bool, err error) {
		list, err = clientset.CoreV1().Pods("default").List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, fmt.Errorf("list pods error: %w", err)
		}
		if len(list.Items) != 4 {
			return false, fmt.Errorf("want 4 pods, got %d", len(list.Items))
		}
		return true, nil
	}, wait.WithContinueOnError(10))
	if err != nil {
		t.Fatal(err)
	}
}

func TestPodControllerRestoresPodIPsOnRestart(t *testing.T) {
	for _, tt := range []struct {
		name         string
		runningFirst bool
		cidrs        []string
		existing     corev1.PodStatus
		want         []corev1.PodIP
	}{
		{
			name:         "default CIDR and legacy podIP",
			runningFirst: true,
			existing:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.100.0.1"},
			want:         []corev1.PodIP{{IP: "10.100.0.2"}},
		},
		{
			name:     "dual-stack node",
			cidrs:    []string{secondPodCIDR, "fd00::/64"},
			existing: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "172.100.0.1", PodIPs: []corev1.PodIP{{IP: "172.100.0.1"}, {IP: "fd00:0000:0000:0000:0000:0000:0000:0001"}}},
			want:     []corev1.PodIP{{IP: "172.100.0.2"}, {IP: "fd00::2"}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			node := &corev1.Node{Name: "node", Spec: corev1.NodeSpec{PodCIDRs: tt.cidrs}}
			running := &corev1.Pod{Name: "running", UID: "running", Namespace: "default", Spec: corev1.PodSpec{NodeName: node.Name}, Status: tt.existing}
			pending := &corev1.Pod{Name: "pending", Namespace: "default", Spec: corev1.PodSpec{NodeName: node.Name}, Status: corev1.PodStatus{Phase: corev1.PodPending}}
			clientset := fake.NewClientset(node, running, pending)
			duplicate := running.DeepCopy()
			duplicate.Name, duplicate.UID = "duplicate", "duplicate"
			if tt.runningFirst {
				if _, err := clientset.CoreV1().Pods(duplicate.Namespace).Create(ctx, duplicate, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			nodes := informer.NewInformer[*corev1.Node, *corev1.NodeList](clientset.CoreV1().Nodes())
			cache, err := nodes.WatchWithCache(ctx, informer.Option{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			eventually(t, "node cache", func() bool { _, ok := cache.Get(node.Name); return ok })
			stage, err := config.UnmarshalWithType[*internalversion.Stage](podfast.DefaultPodReady)
			if err != nil {
				t.Fatal(err)
			}
			lc, err := lifecycle.NewLifecycle([]*internalversion.Stage{stage})
			if err != nil {
				t.Fatal(err)
			}
			pods, err := NewPodController(PodControllerConfig{
				TypedClient:          clientset,
				NodeCacheGetter:      cache,
				NodeIP:               defaultNodeIP,
				CIDR:                 defaultPodCIDR,
				NodeGetFunc:          func(string) (*NodeInfo, bool) { return &NodeInfo{}, true },
				Lifecycle:            resources.NewStaticGetter(lc),
				PlayStageParallelism: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			events := make(chan informer.Event[*corev1.Pod])
			if err := pods.Start(ctx, events); err != nil {
				t.Fatal(err)
			}
			if tt.runningFirst {
				events <- informer.Event[*corev1.Pod]{Type: informer.Sync, Object: running}
				// Deleting one of two existing owners must not release the other's address.
				events <- informer.Event[*corev1.Pod]{Type: informer.Deleted, Object: duplicate}
			}
			events <- informer.Event[*corev1.Pod]{Type: informer.Sync, Object: pending}
			var got *corev1.Pod
			eventually(t, "pending Pod to start", func() bool {
				got, err = clientset.CoreV1().Pods(pending.Namespace).Get(ctx, pending.Name, metav1.GetOptions{})
				return err == nil && got.Status.Phase == corev1.PodRunning
			})
			if !reflect.DeepEqual(got.Status.PodIPs, tt.want) {
				t.Fatalf("allocated %v, want %v while %s still owns %s", got.Status.PodIPs, tt.want, running.Name, running.Status.PodIP)
			}
			if !tt.runningFirst {
				events <- informer.Event[*corev1.Pod]{Type: informer.Sync, Object: running}
			}
			events <- informer.Event[*corev1.Pod]{Type: informer.Deleted, Object: running}
			// Wait for the deletion to finish before requesting another address.
			events <- informer.Event[*corev1.Pod]{Type: informer.Sync, Object: got}
			ip, err := pods.funcPodIPWith(node.Name, false, "", "replacement", "default")
			if err != nil || ip != running.Status.PodIP {
				t.Fatalf("after deletion got %q, %v, want recycled IP %q", ip, err, running.Status.PodIP)
			}
			if len(tt.cidrs) > 1 {
				pool, err := pods.ipPool(tt.cidrs[1])
				if err != nil {
					t.Fatal(err)
				}
				if got := pool.Get(); got != "fd00::1" {
					t.Fatalf("after deletion got %s, want recycled IPv6 address fd00::1", got)
				}
			}
		})
	}
}

func TestPodControllerWaitsForInitialPodIPs(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cs := fake.NewClientset()
	cs.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		cancel()
		return true, nil, apierrors.NewTooManyRequests("retry", 1)
	})
	pods, err := NewPodController(PodControllerConfig{TypedClient: cs, PlayStageParallelism: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := pods.Start(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled startup after failed Pod list, got %v", err)
	}
}

func TestPodControllerReleaseBeforeNodeSync(t *testing.T) {
	ctx := t.Context()
	pod := &corev1.Pod{Name: "running", Namespace: "default", UID: "owner", Spec: corev1.PodSpec{NodeName: "node"}, Status: corev1.PodStatus{PodIP: "10.100.0.1", Phase: corev1.PodRunning}}
	c, err := NewPodController(PodControllerConfig{
		TypedClient: fake.NewClientset(pod),
		NodeGetFunc: func(string) (*NodeInfo, bool) { return nil, false },
		CIDR:        defaultPodCIDR, PlayStageParallelism: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan informer.Event[*corev1.Pod])
	if err := c.Start(ctx, events); err != nil {
		t.Fatal(err)
	}
	if got := c.funcPodIP(); got != "10.100.0.2" {
		t.Fatalf("while held got %s, want 10.100.0.2", got)
	}
	events <- informer.Event[*corev1.Pod]{Type: informer.Deleted, Object: pod}
	// A second event ensures the deletion was processed before the next allocation.
	events <- informer.Event[*corev1.Pod]{Type: informer.Sync, Object: pod}
	if got := c.funcPodIP(); got != pod.Status.PodIP {
		t.Fatalf("after deletion before node sync got %s, want %s", got, pod.Status.PodIP)
	}
}
