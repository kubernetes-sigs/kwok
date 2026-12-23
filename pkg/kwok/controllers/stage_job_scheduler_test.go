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
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"

	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
)

type fakeObj struct{ rv string }

func (o *fakeObj) GetResourceVersion() string { return o.rv }

type testJob = resourceStageJob[*fakeObj]

func newTestJob(key, rv string) testJob {
	return testJob{Resource: &fakeObj{rv: rv}, Key: key, RetryCount: new(uint64), StepIndex: new(uint64)}
}

func newTestScheduler() (*stageJobScheduler[*fakeObj], *clocktesting.FakeClock) {
	fc := clocktesting.NewFakeClock(time.Now())
	return newStageJobScheduler[*fakeObj](fc), fc
}

// takeWithin returns the next job, or ok=false when no job is ready within the time.
func takeWithin(s *stageJobScheduler[*fakeObj], d time.Duration) (testJob, jobLease, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return s.Take(ctx)
}

// take returns the next job, or ok=false when no job is ready after a short wait.
func take(s *stageJobScheduler[*fakeObj]) (testJob, jobLease, bool) {
	return takeWithin(s, 200*time.Millisecond)
}

// mustTake fails the test when no job is ready. It waits long, because a slow machine can delay the queue.
func mustTake(t *testing.T, s *stageJobScheduler[*fakeObj]) (testJob, jobLease) {
	t.Helper()
	job, lease, ok := takeWithin(s, 5*time.Second)
	if !ok {
		t.Fatal("no job is ready, want one")
	}
	return job, lease
}

func mustNotTake(t *testing.T, s *stageJobScheduler[*fakeObj]) {
	t.Helper()
	if job, _, ok := take(s); ok {
		t.Fatalf("got the job of version %s, want none", job.Resource.rv)
	}
}

// step moves the fake clock once the delay queue waits for it.
func step(t *testing.T, fc *clocktesting.FakeClock, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !fc.HasWaiters() {
		if time.Now().After(deadline) {
			t.Fatal("the delay queue did not wait for the clock")
		}
		time.Sleep(time.Millisecond)
	}
	fc.Step(d)
}

func TestOfferOlderCannotReplaceNewer(t *testing.T) {
	s, _ := newTestScheduler()
	first := newTestJob("a", "5")
	s.Offer(first, 0)
	s.Offer(newTestJob("a", "4"), 0)
	s.Offer(newTestJob("a", "5"), 0)

	got, _ := mustTake(t, s)
	if got != first {
		t.Fatalf("got version %s, want the first job of version 5", got.Resource.rv)
	}
	mustNotTake(t, s)
}

func TestOfferNewerReplacesQueued(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "4"), 0)
	newer := newTestJob("a", "5")
	s.Offer(newer, 0)

	got, _ := mustTake(t, s)
	if got != newer {
		t.Fatalf("got version %s, want 5", got.Resource.rv)
	}
	mustNotTake(t, s)
}

func TestTwoWorkersOneKey(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	_, lease := mustTake(t, s)

	second := newTestJob("a", "2")
	s.Offer(second, 0)
	mustNotTake(t, s)

	s.Done(lease, nil)
	got, _ := mustTake(t, s)
	if got != second {
		t.Fatalf("got version %s, want 2", got.Resource.rv)
	}
}

func TestDelayedOlderAfterWrite(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	_, lease := mustTake(t, s)
	s.Wrote(lease, "3")
	s.Done(lease, nil)

	s.Offer(newTestJob("a", "2"), 0)
	if s.has("a") {
		t.Fatal("the late event of version 2 is queued, want it dropped")
	}
	mustNotTake(t, s)

	echo := newTestJob("a", "3")
	s.Offer(echo, 0)
	if got, _ := mustTake(t, s); got != echo {
		t.Fatalf("got version %s, want the echo of version 3", got.Resource.rv)
	}
}

func TestPendingOlderThanWrite(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	_, lease := mustTake(t, s)
	s.Offer(newTestJob("a", "2"), 0)
	s.Wrote(lease, "3")
	s.Done(lease, nil)

	if s.has("a") {
		t.Fatal("the pending event of version 2 is kept, want it dropped")
	}
	mustNotTake(t, s)
}

func TestPendingGoesIntoQueueOnDone(t *testing.T) {
	s, fc := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	_, leaseA := mustTake(t, s)
	pending := newTestJob("a", "2")
	s.Offer(pending, 10*time.Second)

	// the retry of another job that is due at the same time has the lower priority of a retry
	s.Offer(newTestJob("b", "1"), 0)
	retried, leaseB := mustTake(t, s)
	retryAfter := 10 * time.Second
	s.Done(leaseB, &retryAfter)

	fc.Step(4 * time.Second)
	s.Done(leaseA, nil)
	mustNotTake(t, s)

	step(t, fc, 5*time.Second)
	mustNotTake(t, s)

	// the pending event waited 4 seconds, so 6 seconds are left, and it is a fresh job: it comes out before the retry
	step(t, fc, time.Second)
	if got, _ := mustTake(t, s); got != pending {
		t.Fatalf("got %s/%s, want the pending job of key a first", got.Key, got.Resource.rv)
	}
	if got, _ := mustTake(t, s); got != retried {
		t.Fatalf("got %s/%s, want the retry of key b second", got.Key, got.Resource.rv)
	}
}

func TestFailedPatchKeepsPending(t *testing.T) {
	s, fc := newTestScheduler()
	first := newTestJob("a", "1")
	s.Offer(first, 0)
	_, lease := mustTake(t, s)
	pending := newTestJob("a", "2")
	s.Offer(pending, 0)

	backoff := time.Second
	s.Done(lease, &backoff)
	if got, _ := mustTake(t, s); got != pending {
		t.Fatalf("got version %s, want the pending version 2", got.Resource.rv)
	}
	fc.Step(2 * backoff)
	mustNotTake(t, s)
}

func TestRetryAfterPartialWrite(t *testing.T) {
	s, fc := newTestScheduler()
	first := newTestJob("a", "1")
	s.Offer(first, 0)
	_, lease := mustTake(t, s)
	s.Offer(newTestJob("a", "2"), 0)
	s.Wrote(lease, "3")

	backoff := time.Second
	s.Done(lease, &backoff)
	mustNotTake(t, s)

	step(t, fc, backoff)
	got, _ := mustTake(t, s)
	if got != first {
		t.Fatalf("got version %s, want the retry of the first job", got.Resource.rv)
	}
}

func TestDeleteRecreateWhileRunning(t *testing.T) {
	s, fc := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	_, oldLease := mustTake(t, s)

	s.Cancel("a")
	recreated := newTestJob("a", "2")
	s.Offer(recreated, 0)

	s.Wrote(oldLease, "9")
	backoff := time.Second
	s.Done(oldLease, &backoff)

	got, lease := mustTake(t, s)
	if got != recreated {
		t.Fatalf("got version %s, want the job of the re-created object", got.Resource.rv)
	}
	fc.Step(2 * backoff)
	mustNotTake(t, s)

	s.Done(lease, nil)
	newer := newTestJob("a", "5")
	s.Offer(newer, 0)
	if got, _ := mustTake(t, s); got != newer {
		t.Fatalf("got version %s, want 5: the write of the old lease must not count", got.Resource.rv)
	}
}

// A retry continues the steps of a job that wrote in part. When the pending event matches another Stage, playing that Stage would
// lose those steps, so the retry wins, as it does on main. The pending event of the same Stage replays it, see
// TestFailedPatchKeepsPending.
func TestRetryWinsOverPendingEventOfAnotherStage(t *testing.T) {
	s, fc := newTestScheduler()
	first := newTestJob("a", "1")
	first.Stage = &lifecycle.Stage{}
	s.Offer(first, 0)
	_, lease := mustTake(t, s)

	other := newTestJob("a", "3")
	other.Stage = &lifecycle.Stage{}
	s.Offer(other, 0)
	s.Wrote(lease, "3")

	backoff := time.Second
	s.Done(lease, &backoff)
	mustNotTake(t, s)

	step(t, fc, backoff)
	if got, _ := mustTake(t, s); got != first {
		t.Fatalf("got version %s, want the retry of the first job", got.Resource.rv)
	}
}

func TestDoneFreesTheStateOfAnObjectThatWasNotWritten(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	_, lease := mustTake(t, s)
	s.Done(lease, nil)
	if got := s.size(); got != 0 {
		t.Fatalf("size = %d after a job that wrote nothing, want 0", got)
	}

	s.Offer(newTestJob("b", "1"), 0)
	_, lease = mustTake(t, s)
	s.Wrote(lease, "3")
	s.Done(lease, nil)
	if got := s.size(); got != 1 {
		t.Fatalf("size = %d after a job that wrote, want 1: the written version is kept", got)
	}
}

func TestOpaqueVersionPlays(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	_, lease := mustTake(t, s)
	s.Wrote(lease, "3")
	s.Done(lease, nil)

	opaque := newTestJob("a", "abc")
	s.Offer(opaque, 0)
	if got, _ := mustTake(t, s); got != opaque {
		t.Fatalf("got version %s, want abc", got.Resource.rv)
	}

	s.Offer(newTestJob("b", "1"), 0)
	_, leaseB := mustTake(t, s)
	pending := newTestJob("b", "x")
	s.Offer(pending, 0)
	s.Wrote(leaseB, "3")
	s.Done(leaseB, nil)
	if got, _ := mustTake(t, s); got != pending {
		t.Fatalf("got version %s, want the pending version x", got.Resource.rv)
	}
}

func TestEqualEchoPasses(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	_, lease := mustTake(t, s)
	s.Wrote(lease, "3")
	s.Done(lease, nil)

	echo := newTestJob("a", "3")
	s.Offer(echo, 0)
	if got, _ := mustTake(t, s); got != echo {
		t.Fatalf("got version %s, want 3", got.Resource.rv)
	}
}

// A version that cannot be compared is accepted, except when it is the same string as the one of the queued job: a resync
// of the same object must not restart the delay of its job.
func TestOfferSameOpaqueVersionIsDropped(t *testing.T) {
	s, _ := newTestScheduler()
	first := newTestJob("a", "abc")
	s.Offer(first, 0)
	s.Offer(newTestJob("a", "abc"), 0)
	s.Offer(newTestJob("b", ""), 0)
	second := newTestJob("b", "")
	s.Offer(second, 0)

	got := map[string]testJob{}
	for i := 0; i < 2; i++ {
		job, _ := mustTake(t, s)
		got[job.Key] = job
	}
	if got["a"] != first {
		t.Fatal("the job of a was replaced by an event of the same version")
	}
	if got["b"] == second {
		t.Fatal("the job of b was replaced by an event of the same empty version")
	}
	mustNotTake(t, s)
}

// An event that is not newer than the version that the active job plays says nothing new, so it must not wait and replace the
// retry of that job.
func TestOfferNotNewerThanActiveIsDropped(t *testing.T) {
	s, fc := newTestScheduler()
	first := newTestJob("a", "5")
	s.Offer(first, 0)
	_, lease := mustTake(t, s)

	s.Offer(newTestJob("a", "4"), 0)
	s.Offer(newTestJob("a", "5"), 0)
	if s.pendingOf("a") {
		t.Fatal("an event that is not newer than the active job waits as the pending event")
	}

	newer := newTestJob("a", "6")
	s.Offer(newer, 0)
	if !s.pendingOf("a") {
		t.Fatal("a newer event does not wait as the pending event")
	}

	backoff := time.Second
	s.Done(lease, &backoff)
	if got, _ := mustTake(t, s); got != newer {
		t.Fatalf("got version %s, want the newer event", got.Resource.rv)
	}
	fc.Step(2 * backoff)
	mustNotTake(t, s)
}

func TestSupersededMatchesOffer(t *testing.T) {
	written := func(s *stageJobScheduler[*fakeObj]) func() {
		s.Offer(newTestJob("a", "1"), 0)
		_, lease := mustTake(t, s)
		s.Wrote(lease, "3")
		s.Done(lease, nil)
		return func() {}
	}
	queued := func(s *stageJobScheduler[*fakeObj]) func() {
		s.Offer(newTestJob("a", "5"), 0)
		return func() {}
	}
	pending := func(s *stageJobScheduler[*fakeObj]) func() {
		s.Offer(newTestJob("a", "1"), 0)
		_, lease := mustTake(t, s)
		s.Offer(newTestJob("a", "5"), 0)
		return func() { s.Done(lease, nil) }
	}
	tests := []struct {
		name  string
		setup func(*stageJobScheduler[*fakeObj]) func()
		rv    string
		want  bool
	}{
		{"older than written", written, "2", true},
		{"equal to written", written, "3", false},
		{"newer than written", written, "4", false},
		{"opaque against written", written, "abc", false},
		{"older than queued", queued, "4", true},
		{"equal to queued", queued, "5", true},
		{"newer than queued", queued, "6", false},
		{"older than pending", pending, "4", true},
		{"equal to pending", pending, "5", true},
		{"newer than pending", pending, "6", false},
		{"unknown key", func(*stageJobScheduler[*fakeObj]) func() { return func() {} }, "1", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestScheduler()
			finish := tt.setup(s)

			got := s.Superseded("a", tt.rv)
			offered := newTestJob("a", tt.rv)
			s.Offer(offered, 0)
			finish()
			played := false
			for {
				job, lease, ok := take(s)
				if !ok {
					break
				}
				played = played || job == offered
				s.Done(lease, nil)
			}

			if got != tt.want {
				t.Fatalf("Superseded() = %v, want %v", got, tt.want)
			}
			if played == got {
				t.Fatalf("Superseded() = %v but the offered job played = %v: Offer must drop exactly what Superseded reports", got, played)
			}
		})
	}
}

func TestConcurrentOfferTake(t *testing.T) {
	const (
		keys    = 20
		perKey  = 200
		workers = 8
	)
	s := newStageJobScheduler[*fakeObj](clock.RealClock{})

	var (
		running  [keys]atomic.Int32
		seen     sync.Map
		played   [keys]atomic.Int64
		versions [keys]atomic.Int64
		wg       sync.WaitGroup
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var workersDone sync.WaitGroup
	for w := 0; w < workers; w++ {
		workersDone.Add(1)
		go func() {
			defer workersDone.Done()
			for {
				job, lease, ok := s.Take(ctx)
				if !ok {
					return
				}
				k, _ := strconv.Atoi(job.Key)
				if running[k].Add(1) > 1 {
					t.Errorf("two jobs run for key %s", job.Key)
				}
				if _, dup := seen.LoadOrStore(job, true); dup {
					t.Errorf("job %s/%s was returned twice", job.Key, job.Resource.rv)
				}
				v, _ := strconv.ParseInt(job.Resource.rv, 10, 64)
				for {
					p := played[k].Load()
					if v <= p || played[k].CompareAndSwap(p, v) {
						break
					}
				}
				s.Wrote(lease, job.Resource.rv)
				running[k].Add(-1)
				s.Done(lease, nil)
			}
		}()
	}

	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perKey*keys/workers; i++ {
				k := i % keys
				v := versions[k].Add(1)
				s.Offer(newTestJob(strconv.Itoa(k), strconv.FormatInt(v, 10)), 0)
			}
		}()
	}
	wg.Wait()

	// drain: the highest version of every key must have been played
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		done := true
		for k := 0; k < keys; k++ {
			if played[k].Load() != versions[k].Load() {
				done = false
			}
		}
		if done {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	workersDone.Wait()

	for k := 0; k < keys; k++ {
		if played[k].Load() != versions[k].Load() {
			t.Errorf("key %d: highest played version %d, highest offered %d", k, played[k].Load(), versions[k].Load())
		}
	}
}
