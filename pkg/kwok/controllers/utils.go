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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"sync"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/apimachinery/pkg/util/strategicpatch"

	"sigs.k8s.io/kwok/pkg/log"
	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
	utilsmaps "sigs.k8s.io/kwok/pkg/utils/maps"
	utilsnet "sigs.k8s.io/kwok/pkg/utils/net"
	"sigs.k8s.io/kwok/pkg/utils/queue"
	"sigs.k8s.io/kwok/pkg/utils/wait"
)

type ipPool struct {
	mut    sync.Mutex
	used   map[string]struct{}
	usable map[string]struct{}
	cidr   *net.IPNet
	index  int
}

func newIPPool(cidr *net.IPNet) *ipPool {
	return &ipPool{
		used:   make(map[string]struct{}),
		usable: make(map[string]struct{}),
		cidr:   cidr,
	}
}

func (i *ipPool) new() string {
	for {
		i.index++
		ip := utilsnet.AddIP(i.cidr.IP, i.index).String()

		if _, ok := i.used[ip]; ok {
			continue
		}

		i.used[ip] = struct{}{}
		i.usable[ip] = struct{}{}
		return ip
	}
}

func (i *ipPool) Get() string {
	i.mut.Lock()
	defer i.mut.Unlock()
	ip := ""
	if len(i.usable) != 0 {
		for s := range i.usable {
			ip = s
			break
		}
	}
	if ip == "" {
		ip = i.new()
	}
	delete(i.usable, ip)
	i.used[ip] = struct{}{}
	return ip
}

func (i *ipPool) Put(ip string) {
	i.mut.Lock()
	defer i.mut.Unlock()
	if !i.cidr.Contains(net.ParseIP(ip)) {
		return
	}
	delete(i.used, ip)
	i.usable[ip] = struct{}{}
}

func (i *ipPool) Use(ip string) {
	i.mut.Lock()
	defer i.mut.Unlock()
	if !i.cidr.Contains(net.ParseIP(ip)) {
		return
	}
	i.used[ip] = struct{}{}
}

func labelsParse(selector string) (labels.Selector, error) {
	if selector == "" {
		return nil, nil
	}
	return labels.Parse(selector)
}

type resourceStageJob[T any] struct {
	Resource T
	Stage    *lifecycle.Stage
	Key      string
	// RetryCount is used for tracking the retry times of a job.
	// Must be initialized to 0.
	RetryCount *uint64
	// StepIndex is used to record what has been executed.
	// Must be initialized to 0.
	StepIndex *uint64
}

// resourceVersioned is the subset of a resource needed to order stage jobs by
// resourceVersion. It is satisfied by typed Kubernetes objects and by
// *unstructured.Unstructured alike.
type resourceVersioned interface {
	comparable
	GetResourceVersion() string
}

// scheduleStageJob schedules job for job.Key on the delay queue, keeping the
// mapping and the queue in sync.
//
// The mapping is read and claimed with a single LoadOrStore, so an absent key
// is inserted without a separate Load. When the key is present, the incoming
// job is compared with the scheduled one by resourceVersion: a version that is
// not newer discards the incoming job and leaves the mapping and the queue
// untouched, because the concurrent schedule stands. Otherwise the mapping is
// committed with CompareAndSwap; a failed swap means the entry changed
// concurrently, so the load-decide-commit is retried against the new entry. On
// a committed replacement the old queue entry is canceled before the new one
// is added.
// resourceVersion is compared with
// k8s.io/apimachinery/pkg/util/resourceversion.CompareResourceVersion;
// unparseable values fail the comparison and fall back to replacing.
func scheduleStageJob[T resourceVersioned](
	ctx context.Context,
	mapping *utilsmaps.SyncMap[string, resourceStageJob[T]],
	delayQueue queue.WeightDelayingQueue[resourceStageJob[T]],
	job resourceStageJob[T],
	delay time.Duration,
	weight int,
) {
	for {
		select {
		case <-ctx.Done():
			// Graceful shutdown: do not keep retrying forever.
			return
		default:
		}

		old, loaded := mapping.LoadOrStore(job.Key, job)
		if !loaded {
			// Absent key: stored by this call, so there is nothing scheduled
			// to compare with or cancel.
			delayQueue.AddWeightAfter(job, weight, delay)
			return
		}

		compare, err := resourceversion.CompareResourceVersion(job.Resource.GetResourceVersion(), old.Resource.GetResourceVersion())
		if err == nil && compare <= 0 {
			logger := log.FromContext(ctx)
			logger.Debug("Discard stage job, resourceVersion is not newer",
				"key", job.Key,
				"stage", job.Stage.Name(),
				"resourceVersion", job.Resource.GetResourceVersion(),
				"scheduledResourceVersion", old.Resource.GetResourceVersion(),
			)
			return
		}

		if !mapping.CompareAndSwap(job.Key, old, job) {
			// The entry changed concurrently; read it again and decide again.
			continue
		}

		if !delayQueue.Cancel(old) {
			logger := log.FromContext(ctx)
			logger.Debug("Failed to cancel stage",
				"stage", job.Stage.Name(),
			)
		}
		delayQueue.AddWeightAfter(job, weight, delay)
		return
	}
}

// defaultBackoff provides a backoff setting for kwok controllers to apply failed jobs
func defaultBackoff() wait.Backoff {
	return wait.Backoff{Duration: 1 * time.Second, Factor: 2.0, Jitter: 0.2, Cap: 32 * time.Minute}
}

// backoffDelayByStep calculates the backoff delay period based on steps
func backoffDelayByStep(steps uint64, c wait.Backoff) time.Duration {
	delay := math.Min(
		float64(c.Duration)*math.Pow(c.Factor, float64(steps)),
		float64(c.Cap))
	return wait.Jitter(time.Duration(delay), c.Jitter)
}

// shouldRetry determines if a certain error needs to be retried
func shouldRetry(err error) bool {
	// if apiserver is not reachable
	if utilnet.IsConnectionRefused(err) {
		return true
	}
	// if it is a network issue reported by apiserver side
	if apierrors.IsServerTimeout(err) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsServiceUnavailable(err) ||
		apierrors.IsTooManyRequests(err) {
		return true
	}
	// ignore all other cases
	return false
}

func checkNeedPatchWithTyped[T any](obj T, patchData []byte, patchType types.PatchType) (bool, error) {
	switch patchType {
	case types.JSONPatchType:
		return checkNeedJSONPatch(obj, patchData)
	case types.StrategicMergePatchType:
		return checkNeedStrategicMergePatchWithTyped(obj, patchData)
	case types.MergePatchType:
		return checkNeedMergePatchWithTyped(obj, patchData)
	}
	return false, fmt.Errorf("unknown patch type %s", patchType)
}

func checkNeedPatch(obj any, patchData []byte, patchType types.PatchType, schema strategicpatch.LookupPatchMeta) (bool, error) {
	switch patchType {
	case types.JSONPatchType:
		return checkNeedJSONPatch(obj, patchData)
	case types.StrategicMergePatchType:
		return checkNeedStrategicMergePatchWithMeta(obj, patchData, schema)
	case types.MergePatchType:
		return checkNeedMergePatch(obj, patchData)
	}
	return false, fmt.Errorf("unknown patch type %s", patchType)
}

// checkNeedStrategicMergePatchWithTyped checks if the object needs to be patched
func checkNeedStrategicMergePatchWithTyped[T any](obj T, patchData []byte) (bool, error) {
	original, err := json.Marshal(obj)
	if err != nil {
		return false, err
	}

	sum, err := strategicpatch.StrategicMergePatch(original, patchData, obj)
	if err != nil {
		return false, err
	}

	var tmp T
	err = json.Unmarshal(sum, &tmp)
	if err != nil {
		return false, err
	}

	dist, err := json.Marshal(tmp)
	if err != nil {
		return false, err
	}

	if bytes.Equal(original, dist) {
		return false, nil
	}

	return true, nil
}

// checkNeedMergePatchWithTyped checks if the object needs to be patched
func checkNeedMergePatchWithTyped[T any](obj T, patchData []byte) (bool, error) {
	original, err := json.Marshal(obj)
	if err != nil {
		return false, err
	}

	sum, err := jsonpatch.MergePatch(original, patchData)
	if err != nil {
		return false, err
	}

	var tmp T
	err = json.Unmarshal(sum, &tmp)
	if err != nil {
		return false, err
	}

	dist, err := json.Marshal(tmp)
	if err != nil {
		return false, err
	}

	if bytes.Equal(original, dist) {
		return false, nil
	}

	return true, nil
}

// checkNeedJSONPatch checks if the object needs to be patched
func checkNeedJSONPatch(obj any, patchData []byte) (bool, error) {
	original, err := json.Marshal(obj)
	if err != nil {
		return false, err
	}

	patch, err := jsonpatch.DecodePatch(patchData)
	if err != nil {
		return false, err
	}

	sum, err := patch.Apply(original)
	if err != nil {
		return false, err
	}

	if bytes.Equal(original, sum) {
		return false, nil
	}

	return true, nil
}

func checkNeedStrategicMergePatchWithMeta(obj any, patchData []byte, schema strategicpatch.LookupPatchMeta) (bool, error) {
	original, err := json.Marshal(obj)
	if err != nil {
		return false, err
	}

	sum, err := strategicpatch.StrategicMergePatchUsingLookupPatchMeta(original, patchData, schema)
	if err != nil {
		return false, err
	}

	if bytes.Equal(sum, original) {
		return false, nil
	}

	return true, nil
}

func checkNeedMergePatch(obj any, patchData []byte) (bool, error) {
	original, err := json.Marshal(obj)
	if err != nil {
		return false, err
	}

	sum, err := jsonpatch.MergePatch(original, patchData)
	if err != nil {
		return false, err
	}

	if bytes.Equal(sum, original) {
		return false, nil
	}

	return true, nil
}
