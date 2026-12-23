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
	"encoding/json"
	"fmt"
	"math"
	"net"
	"slices"
	"sync"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/strategicpatch"

	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
	utilsnet "sigs.k8s.io/kwok/pkg/utils/net"
	"sigs.k8s.io/kwok/pkg/utils/wait"
)

// The node cache can lag pod events at startup. Remember which pool actually
// passed each reserved address so a deletion can recycle it without the node.
type ipReservation struct {
	owners    []types.UID
	skippedBy *ipPool
}

type ipReservations struct {
	mu   sync.Mutex
	byIP map[string]*ipReservation
}

// Only a sequential allocation advances the cursor and needs the address
// returned explicitly on release.
func (r *ipReservations) held(ip string, advancing *ipPool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.byIP[ip]
	if entry == nil {
		return false
	}
	if advancing != nil {
		entry.skippedBy = advancing
	}
	return true
}

// release reports whether the address belongs to the startup snapshot.
// An unrelated deletion must never free another pod's address.
func (r *ipReservations) release(ip string, uid types.UID) bool {
	r.mu.Lock()
	entry := r.byIP[ip]
	if entry == nil {
		r.mu.Unlock()
		return false
	}
	if n := slices.Index(entry.owners, uid); n >= 0 {
		entry.owners = slices.Delete(entry.owners, n, n+1)
	}
	if len(entry.owners) != 0 {
		r.mu.Unlock()
		return true
	}
	delete(r.byIP, ip)
	r.mu.Unlock()

	// Never acquire a pool lock while holding the reservations lock.
	if entry.skippedBy != nil {
		entry.skippedBy.Put(ip)
	}
	return true
}

type ipPool struct {
	reserved *ipReservations
	mut      sync.Mutex
	used     map[string]struct{}
	usable   map[string]struct{}
	cidr     *net.IPNet
	index    int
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

		if i.reserved != nil && i.reserved.held(ip, i) {
			continue
		}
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
	if i.reserved != nil && i.reserved.held(ip, nil) {
		return
	}
	delete(i.usable, ip)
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
