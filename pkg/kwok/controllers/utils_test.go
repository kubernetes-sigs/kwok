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
	"encoding/json"
	"errors"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	fakeclock "k8s.io/utils/clock/testing"

	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
	utilsmaps "sigs.k8s.io/kwok/pkg/utils/maps"
	utilsnet "sigs.k8s.io/kwok/pkg/utils/net"
	"sigs.k8s.io/kwok/pkg/utils/queue"
)

func Test_ipPool_new(t *testing.T) {
	testCIDR := "172.30.40.0/24"
	netCIDR, _ := utilsnet.ParseCIDR(testCIDR)
	type fields struct {
		cidr  *net.IPNet
		index uint64
	}
	tests := []struct {
		name   string
		fields fields
		want   string
	}{
		{
			name: "test ipPool get new ip",
			fields: fields{
				cidr:  netCIDR,
				index: 0,
			},
			want: "172.30.40.1",
		},
		{
			name: "test ipPool get new ipv6 ip",
			fields: fields{
				cidr: func() *net.IPNet {
					cidr, _ := utilsnet.ParseCIDR("2001:db8::/64")
					return cidr
				}(),
				index: 0,
			},
			want: "2001:db8::1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pool := newIPPool(tt.fields.cidr)
			if got := pool.new(); got != tt.want {
				t.Errorf("new() = %v, want %v", got, tt.want)
			}
		})
	}
}

func genResource(resource string) schema.GroupResource {
	return schema.GroupResource{Group: "", Resource: resource}
}

func Test_shouldRetry(t *testing.T) {
	var testCases = []struct {
		name     string
		input    error
		expected bool
	}{
		{
			name:     "connection refused error",
			input:    syscall.ECONNREFUSED,
			expected: true,
		},
		{
			name:     "too many request error",
			input:    apierrors.NewTooManyRequests("foo", 1),
			expected: true,
		},
		{
			name:     "resource not found error",
			input:    apierrors.NewNotFound(genResource("foo"), "bar"),
			expected: false,
		},
		{
			name:     "resource conflict error",
			input:    apierrors.NewConflict(genResource("foo"), "bar", errors.New("message")),
			expected: false,
		},
		{
			name:     "marshal error",
			input:    &json.UnsupportedTypeError{},
			expected: false,
		},
		{
			name:     "unknown error",
			input:    errors.New("an weird error"),
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if shouldRetry(tc.input) != tc.expected {
				t.Errorf("expected: %t", tc.expected)
			}
		})
	}
}

func testStageJob(resourceVersion string) resourceStageJob[*corev1.Pod] {
	return resourceStageJob[*corev1.Pod]{
		Resource: &corev1.Pod{
			Name:            "pod-a",
			Namespace:       "default",
			ResourceVersion: resourceVersion,
		},
		Stage: &lifecycle.Stage{},
		Key:   "default/pod-a",
	}
}

func Test_scheduleStageJob_staleDiscarded(t *testing.T) {
	ctx := context.Background()
	mapping := &utilsmaps.SyncMap[string, resourceStageJob[*corev1.Pod]]{}
	dq := queue.NewWeightDelayingQueue[resourceStageJob[*corev1.Pod]](fakeclock.NewFakeClock(time.Now()))

	old := testStageJob("10")
	scheduleStageJob(ctx, mapping, dq, old, 0, 1)
	scheduleStageJob(ctx, mapping, dq, testStageJob("5"), 0, 1)

	got, ok := mapping.Load("default/pod-a")
	if !ok {
		t.Fatal("scheduled job missing from mapping")
	}
	if got.Resource != old.Resource {
		t.Fatalf("mapping holds %q, want the originally scheduled 10: stale job replaced it", got.Resource.ResourceVersion)
	}

	job, ok := dq.Get()
	if !ok || job.Resource != old.Resource {
		t.Fatalf("queue delivered %v, want only the originally scheduled job: stale job reached the queue", job.Resource.ResourceVersion)
	}
	if dq.Len() != 0 {
		t.Fatalf("queue length = %d after draining, want 0", dq.Len())
	}
}

func Test_scheduleStageJob_equalDiscarded(t *testing.T) {
	ctx := context.Background()
	mapping := &utilsmaps.SyncMap[string, resourceStageJob[*corev1.Pod]]{}
	dq := queue.NewWeightDelayingQueue[resourceStageJob[*corev1.Pod]](fakeclock.NewFakeClock(time.Now()))

	old := testStageJob("10")
	scheduleStageJob(ctx, mapping, dq, old, 0, 1)
	scheduleStageJob(ctx, mapping, dq, testStageJob("10"), 0, 1)

	got, ok := mapping.Load("default/pod-a")
	if !ok || got.Resource != old.Resource {
		t.Fatal("mapping does not hold the originally scheduled job: equal resourceVersion replaced it")
	}
	job, ok := dq.Get()
	if !ok || job.Resource.ResourceVersion != "10" {
		t.Fatalf("queue delivered %q, want 10", job.Resource.ResourceVersion)
	}
}

func Test_scheduleStageJob_newerReplaces(t *testing.T) {
	ctx := context.Background()
	clock := fakeclock.NewFakeClock(time.Now())
	mapping := &utilsmaps.SyncMap[string, resourceStageJob[*corev1.Pod]]{}
	dq := queue.NewWeightDelayingQueue[resourceStageJob[*corev1.Pod]](clock)

	scheduleStageJob(ctx, mapping, dq, testStageJob("10"), time.Second, 1)
	scheduleStageJob(ctx, mapping, dq, testStageJob("11"), time.Second, 1)

	got, ok := mapping.Load("default/pod-a")
	if !ok || got.Resource.ResourceVersion != "11" {
		t.Fatalf("mapping holds %q, want 11", got.Resource.ResourceVersion)
	}

	clock.Step(2 * time.Second)

	var delivered string
	err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, time.Second, true, func(ctx context.Context) (bool, error) {
		job, ok := dq.Get()
		if !ok {
			return false, nil
		}
		delivered = job.Resource.ResourceVersion
		return true, nil
	})
	if err != nil {
		t.Fatalf("timed out waiting for the replacement job: %v", err)
	}
	if delivered != "11" {
		t.Fatalf("delivered %q, want 11: the replaced job was not canceled", delivered)
	}

	err = wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, time.Second, true, func(ctx context.Context) (bool, error) {
		if _, ok := dq.Get(); ok {
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		t.Fatalf("the canceled scheduled entry was delivered again: %v", err)
	}
}

func Test_scheduleStageJob_concurrentSchedule(t *testing.T) {
	// Repeat the race so the goroutines interleave differently: exactly one
	// LoadOrStore claims the absent key, and the other replaces the job it
	// sees because its resourceVersion is newer.
	for range 25 {
		ctx := context.Background()
		mapping := &utilsmaps.SyncMap[string, resourceStageJob[*corev1.Pod]]{}
		dq := queue.NewWeightDelayingQueue[resourceStageJob[*corev1.Pod]](fakeclock.NewFakeClock(time.Now()))

		versions := []string{"10", "11"}
		var wg sync.WaitGroup
		for _, resourceVersion := range versions {
			wg.Add(1)
			go func(resourceVersion string) {
				defer wg.Done()
				scheduleStageJob(ctx, mapping, dq, testStageJob(resourceVersion), 0, 1)
			}(resourceVersion)
		}
		wg.Wait()

		winner, ok := mapping.Load("default/pod-a")
		if !ok {
			t.Fatal("no job scheduled in mapping")
		}
		winnerVersion := winner.Resource.ResourceVersion
		if winnerVersion != "10" && winnerVersion != "11" {
			t.Fatalf("mapping holds %q, want one of the raced jobs 10 or 11", winnerVersion)
		}

		// With delay 0 the adds land in the ready queue, where Cancel is a
		// no-op, so a retrying loser can deliver its (superseded) job too.
		// The stable guarantees are: only raced jobs are delivered, and the
		// job matching the final mapping entry is not lost.
		delivered := map[string]bool{}
		for {
			job, ok := dq.Get()
			if !ok {
				break
			}
			delivered[job.Resource.ResourceVersion] = true
		}
		if len(delivered) == 0 {
			t.Fatal("nothing was delivered from the queue")
		}
		for version := range delivered {
			if version != "10" && version != "11" {
				t.Fatalf("queue delivered unexpected job %q", version)
			}
		}
		if !delivered[winnerVersion] {
			t.Fatalf("queue delivered %v, want it to include the final mapping entry %q: the winning schedule was lost", delivered, winnerVersion)
		}
	}
}

func Test_scheduleStageJob_unparseableReplaces(t *testing.T) {
	ctx := context.Background()
	mapping := &utilsmaps.SyncMap[string, resourceStageJob[*corev1.Pod]]{}
	dq := queue.NewWeightDelayingQueue[resourceStageJob[*corev1.Pod]](fakeclock.NewFakeClock(time.Now()))

	scheduleStageJob(ctx, mapping, dq, testStageJob("abc"), 0, 1)
	scheduleStageJob(ctx, mapping, dq, testStageJob("5"), 0, 1)

	got, ok := mapping.Load("default/pod-a")
	if !ok || got.Resource.ResourceVersion != "5" {
		t.Fatalf("mapping holds %q, want 5: unparseable version did not fall back to replace", got.Resource.ResourceVersion)
	}
}
