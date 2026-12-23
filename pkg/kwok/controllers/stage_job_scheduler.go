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
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/resourceversion"

	"sigs.k8s.io/kwok/pkg/utils/queue"
)

// resourceVersioned is the subset of a resource needed to order stage jobs by resource version.
type resourceVersioned interface {
	comparable
	GetResourceVersion() string
}

// jobLease identifies the job that a worker took, so that a job of an object that was cancelled meanwhile changes nothing.
type jobLease struct {
	key string
	id  uint64
}

type activeJob[T resourceVersioned] struct {
	id  uint64
	job resourceStageJob[T]
}

type pendingJob[T resourceVersioned] struct {
	job resourceStageJob[T]
	due time.Time
}

// keyJobs is the state of one object. It follows the kubelet pod workers: active is the job a worker plays,
// pending is the newest event that came meanwhile, and written is the version of our last write, like apiStatusVersions.
type keyJobs[T resourceVersioned] struct {
	queued  *resourceStageJob[T]
	active  *activeJob[T]
	pending *pendingJob[T]
	written string
}

// A fresh job has the highest priority (weight 0), so a retry, which has weight 1, never blocks a new job.
const (
	freshJobWeight = 0
	retryJobWeight = 1
)

// stageJobScheduler decides, for each object, which Stage job is queued, which one is played and which events are dropped.
// It plays one job per object at a time, keeps only the newest event that waits, and drops an event that is strictly
// older than our last write, because that write already covers it.
type stageJobScheduler[T resourceVersioned] struct {
	queue queue.WeightDelayingQueue[resourceStageJob[T]]
	clock queue.Clock

	mut  sync.Mutex
	last uint64
	keys map[string]*keyJobs[T]
}

func newStageJobScheduler[T resourceVersioned](clock queue.Clock) *stageJobScheduler[T] {
	return &stageJobScheduler[T]{
		queue: queue.NewWeightDelayingQueue[resourceStageJob[T]](clock),
		clock: clock,
		keys:  map[string]*keyJobs[T]{},
	}
}

// Superseded tells that Offer would drop an event of this version. It changes nothing.
func (s *stageJobScheduler[T]) Superseded(key, resourceVersion string) bool {
	s.mut.Lock()
	defer s.mut.Unlock()
	return superseded(s.keys[key], resourceVersion)
}

// Offer queues the job of a new event, or keeps it as the pending event while a job of the same object is played.
func (s *stageJobScheduler[T]) Offer(job resourceStageJob[T], delay time.Duration) {
	s.mut.Lock()
	defer s.mut.Unlock()

	st := s.keys[job.Key]
	if superseded(st, job.Resource.GetResourceVersion()) {
		return
	}
	if st == nil {
		st = &keyJobs[T]{}
		s.keys[job.Key] = st
	}

	if st.active != nil {
		st.pending = &pendingJob[T]{job: job, due: s.clock.Now().Add(delay)}
		return
	}
	s.enqueue(st, job, freshJobWeight, delay)
}

// Take waits for the next job and marks it as the one played for its object.
// A job that is no longer the queued job of its object is skipped, because Cancel cannot remove it once it is ready.
func (s *stageJobScheduler[T]) Take(ctx context.Context) (job resourceStageJob[T], lease jobLease, ok bool) {
	for {
		job, ok = s.queue.GetOrWaitWithDone(ctx.Done())
		if !ok {
			return job, lease, false
		}

		s.mut.Lock()
		st := s.keys[job.Key]
		if st == nil || st.queued == nil || *st.queued != job {
			s.mut.Unlock()
			continue
		}
		st.queued = nil
		s.last++
		st.active = &activeJob[T]{id: s.last, job: job}
		lease = jobLease{key: job.Key, id: s.last}
		s.mut.Unlock()
		return job, lease, true
	}
}

// Wrote records the version that a successful write of the job returned. An empty version changes nothing.
func (s *stageJobScheduler[T]) Wrote(lease jobLease, resourceVersion string) {
	s.mut.Lock()
	defer s.mut.Unlock()

	st := s.current(lease)
	if st == nil || resourceVersion == "" {
		return
	}
	if st.written == "" || !strictlyOlder(resourceVersion, st.written) {
		st.written = resourceVersion
	}
}

// Done ends the job of the lease. The pending event goes into the queue, unless our write already covers it, and the retry of
// the job is then dropped. A pending event of another Stage does not replace a retry, because the retry has the steps of the
// job that are not done. Otherwise the job is queued again after retryAfter, if it is set.
func (s *stageJobScheduler[T]) Done(lease jobLease, retryAfter *time.Duration) {
	s.mut.Lock()
	defer s.mut.Unlock()

	st := s.current(lease)
	if st == nil {
		return
	}
	job := st.active.job
	st.active = nil

	pending := st.pending
	st.pending = nil
	switch {
	case pending != nil && !strictlyOlder(pending.job.Resource.GetResourceVersion(), st.written) &&
		(retryAfter == nil || pending.job.Stage == job.Stage):
		remaining := pending.due.Sub(s.clock.Now())
		if remaining < 0 {
			remaining = 0
		}
		s.enqueue(st, pending.job, freshJobWeight, remaining)
	case retryAfter != nil:
		// a retry continues the steps of the same job, so it is not compared with the written version
		s.enqueue(st, job, retryJobWeight, *retryAfter)
	}
	if st.queued == nil && st.written == "" {
		delete(s.keys, lease.key)
	}
}

// Cancel forgets an object that is gone. A job that is still played ends without effect.
func (s *stageJobScheduler[T]) Cancel(key string) {
	s.mut.Lock()
	defer s.mut.Unlock()

	if st := s.keys[key]; st != nil && st.queued != nil {
		s.queue.Cancel(*st.queued)
	}
	delete(s.keys, key)
}

// current returns the state of the lease, or nil if the object was cancelled or another job is played now.
func (s *stageJobScheduler[T]) current(lease jobLease) *keyJobs[T] {
	st := s.keys[lease.key]
	if st == nil || st.active == nil || st.active.id != lease.id {
		return nil
	}
	return st
}

// enqueue replaces the queued job of the object. The caller holds the mutex.
func (s *stageJobScheduler[T]) enqueue(st *keyJobs[T], job resourceStageJob[T], weight int, delay time.Duration) {
	if st.queued != nil {
		s.queue.Cancel(*st.queued)
	}
	queued := job
	st.queued = &queued
	s.queue.AddWeightAfter(job, weight, delay)
}

// superseded tells that an event of this version is dropped: it is strictly older than our last write, or it is not newer
// than the active, the pending or the queued job. A version that cannot be compared is dropped only when it is the same string.
func superseded[T resourceVersioned](st *keyJobs[T], resourceVersion string) bool {
	if st == nil {
		return false
	}
	if strictlyOlder(resourceVersion, st.written) {
		return true
	}
	if st.active != nil && notNewer(resourceVersion, st.active.job.Resource.GetResourceVersion()) {
		return true
	}
	if st.pending != nil && notNewer(resourceVersion, st.pending.job.Resource.GetResourceVersion()) {
		return true
	}
	return st.queued != nil && notNewer(resourceVersion, st.queued.Resource.GetResourceVersion())
}

// strictlyOlder tells that a is older than b. An empty b or a pair that cannot be compared is not older.
func strictlyOlder(a, b string) bool {
	if b == "" {
		return false
	}
	c, err := resourceversion.CompareResourceVersion(a, b)
	return err == nil && c < 0
}

// notNewer tells that a is the same as b or older. A pair that cannot be compared is newer, unless it is the same string.
func notNewer(a, b string) bool {
	if a == b {
		return true
	}
	c, err := resourceversion.CompareResourceVersion(a, b)
	return err == nil && c <= 0
}
