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

package informer

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
)

// scriptedWatcher hands each list and each watch request to the test.
type scriptedWatcher struct {
	listRV  string // the resource version of the lists it returns
	lists   chan metav1.ListOptions
	watches chan scriptedWatch
}

type scriptedWatch struct {
	opts metav1.ListOptions
	*watch.FakeWatcher
}

func newScriptedWatcher(listRV string) *scriptedWatcher {
	return &scriptedWatcher{
		listRV:  listRV,
		lists:   make(chan metav1.ListOptions, 10),
		watches: make(chan scriptedWatch, 10),
	}
}

func (s *scriptedWatcher) List(_ context.Context, opts metav1.ListOptions) (*corev1.PodList, error) {
	s.lists <- opts
	return &corev1.PodList{
		ListMeta: metav1.ListMeta{ResourceVersion: s.listRV},
		Items:    []corev1.Pod{*pod("listed", "5")},
	}, nil
}

func (s *scriptedWatcher) Watch(_ context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	w := scriptedWatch{opts: opts, FakeWatcher: watch.NewFake()}
	s.watches <- w
	return w, nil
}

func pod(name, rv string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", ResourceVersion: rv}}
}

func receive[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func wantEvent(t *testing.T, events <-chan Event[*corev1.Pod], typ EventType, name string) {
	t.Helper()
	event := receive(t, string(typ)+" of "+name, events)
	if event.Type != typ || event.Object.Name != name {
		t.Fatalf("got %s of %s, want %s of %s", event.Type, event.Object.Name, typ, name)
	}
}

func wantRV(t *testing.T, what string, opts metav1.ListOptions, want string) {
	t.Helper()
	if opts.ResourceVersion != want {
		t.Fatalf("%s has resource version %q, want %q", what, opts.ResourceVersion, want)
	}
	if opts.FieldSelector != "spec.nodeName!=" {
		t.Fatalf("%s has field selector %q", what, opts.FieldSelector)
	}
}

// TestInformerResumesWatch checks which resource version each way to watch asks for.
func TestInformerResumesWatch(t *testing.T) {
	type podInformer = Informer[*corev1.Pod, *corev1.PodList]
	for name, tt := range map[string]struct {
		listed EventType
		start  func(ctx context.Context, i *podInformer, opt Option, events chan<- Event[*corev1.Pod]) error
	}{
		"Watch": {
			listed: Sync,
			start: func(ctx context.Context, i *podInformer, opt Option, events chan<- Event[*corev1.Pod]) error {
				return i.Watch(ctx, opt, events)
			},
		},
		"WatchWithCache": {
			listed: Added,
			start: func(ctx context.Context, i *podInformer, opt Option, events chan<- Event[*corev1.Pod]) error {
				_, err := i.WatchWithCache(ctx, opt, events)
				return err
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			lw := newScriptedWatcher("10")
			events := make(chan Event[*corev1.Pod], 10)
			err := tt.start(t.Context(), NewInformer[*corev1.Pod, *corev1.PodList](lw), Option{FieldSelector: "spec.nodeName!="}, events)
			if err != nil {
				t.Fatal(err)
			}

			wantRV(t, "first list", receive(t, "first list", lw.lists), "0")
			wantEvent(t, events, tt.listed, "listed")
			w := receive(t, "first watch", lw.watches)
			wantRV(t, "first watch", w.opts, "10")

			// The watch is closed after an event: the next one starts at that event.
			w.Add(pod("a", "11"))
			wantEvent(t, events, Added, "a")
			w.Stop()
			w = receive(t, "watch after an event", lw.watches)
			wantRV(t, "watch after an event", w.opts, "11")

			// A deletion that happened while no watch was open is delivered.
			w.Delete(pod("a", "12"))
			wantEvent(t, events, Deleted, "a")

			// The watch is closed after a bookmark: the next one starts at the bookmark.
			w.Action(watch.Bookmark, pod("", "20"))
			w.Stop()
			w = receive(t, "watch after a bookmark", lw.watches)
			wantRV(t, "watch after a bookmark", w.opts, "20")
			if n := len(lw.lists); n != 0 {
				t.Fatalf("%d lists after a closed watch, want none", n)
			}

			// The version is too old for the API server: list again, not older than what was seen.
			lw.listRV = "30"
			expired := apierrors.NewResourceExpired("too old resource version").Status()
			w.Error(&expired)
			wantRV(t, "list after 410", receive(t, "list after 410", lw.lists), "20")
			w = receive(t, "watch after 410", lw.watches)
			wantRV(t, "watch after 410", w.opts, "30")
		})
	}
}
