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

package informer

import (
	"context"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
)

// EventType defines the possible types of events.
type EventType string

// Event types.
const (
	Added    EventType = "ADDED"
	Modified EventType = "MODIFIED"
	Deleted  EventType = "DELETED"
	Sync     EventType = "SYNC"
)

// Event represents a single event to a watched resource.
type Event[T runtime.Object] struct {
	// Type is Added, Modified, Deleted, or Sync.
	Type EventType

	// Object is:
	//  * If Type is Added, Modified or Sync: the new state of the object.
	//  * If Type is Deleted: the state of the object immediately before deletion.
	Object T
}

// Watcher is an interface for objects that know how to watch resources.
type Watcher[T runtime.Object, L runtime.Object] interface {
	// List returns an object containing a list of the resources matching the provided options.
	List(ctx context.Context, opts metav1.ListOptions) (L, error)
	// Watch returns an object that watches the resources matching the provided options.
	Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error)
}

// Option is used to filter events.
type Option struct {
	LabelSelector      string
	FieldSelector      string
	AnnotationSelector string
	EnableListPager    bool
	EnableStreamWatch  bool
	labelSelector      labels.Selector
	annotationSelector labels.Selector
}

// setupSelectors sets only the selectors.
// The resource version stays as the reflector chose it, so that a watch that was closed
// resumes from the last event instead of replaying every object.
func (o *Option) setupSelectors(opts *metav1.ListOptions) {
	if o.LabelSelector != "" {
		opts.LabelSelector = o.LabelSelector
	}
	if o.FieldSelector != "" {
		opts.FieldSelector = o.FieldSelector
	}
}

func (o *Option) toListOptions() metav1.ListOptions {
	opts := metav1.ListOptions{}
	o.setupSelectors(&opts)
	if !o.EnableListPager || o.EnableStreamWatch {
		opts.ResourceVersion = "0"
	}
	return opts
}

func (o *Option) filter(obj any) (bool, error) {
	accessor, err := meta.Accessor(obj)
	if err != nil {
		return false, err
	}

	if o.LabelSelector != "" {
		if o.labelSelector == nil {
			o.labelSelector, err = labels.Parse(o.LabelSelector)
			if err != nil {
				return false, err
			}
		}

		resourceLabels := accessor.GetLabels()
		if len(resourceLabels) == 0 || !o.labelSelector.Matches(labels.Set(resourceLabels)) {
			return false, nil
		}
	}

	if o.AnnotationSelector != "" {
		if o.annotationSelector == nil {
			o.annotationSelector, err = labels.Parse(o.AnnotationSelector)
			if err != nil {
				return false, err
			}
		}

		annotations := accessor.GetAnnotations()
		if len(annotations) == 0 || !o.annotationSelector.Matches(labels.Set(annotations)) {
			return false, nil
		}
	}

	return true, nil
}
