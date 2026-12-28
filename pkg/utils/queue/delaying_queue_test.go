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

package queue

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	fakeclock "k8s.io/utils/clock/testing"

	"sigs.k8s.io/kwok/pkg/utils/wait"
)

func TestSimpleAddAfter(t *testing.T) {
	fakeClock := fakeclock.NewFakeClock(time.Now())
	dq := NewDelayingQueue[string](fakeClock)

	first := "foo"
	dq.AddAfter(first, 50*time.Millisecond)

	// Simulate clock time passed
	fakeClock.Step(10 * time.Millisecond)
	err := checkIncreased(dq)
	if err != nil {
		t.Fatal(err)
	}

	fakeClock.Step(100 * time.Millisecond)
	err = checkLength(dq, 1)
	if err != nil {
		t.Fatal(err)
	}
}

func TestCancel(t *testing.T) {
	fakeClock := fakeclock.NewFakeClock(time.Now())
	dq := NewDelayingQueue[string](fakeClock)

	first := "foo"

	dq.AddAfter(first, 500*time.Millisecond)

	fakeClock.Step(100 * time.Millisecond)
	dq.Cancel(first)

	fakeClock.Step(1 * time.Second)
	err := checkIncreased(dq)
	if err != nil {
		t.Fatal(err)
	}
}

// TestAddTwo tests the case where the former added element has a larger delayed duration than
// the element added later.
func TestAddTwo(t *testing.T) {
	fakeClock := fakeclock.NewFakeClock(time.Now())
	dq := NewDelayingQueue[string](fakeClock)

	first := "foo"
	second := "bar"

	dq.AddAfter(first, 1*time.Second)
	dq.AddAfter(second, 500*time.Millisecond)

	fakeClock.Step(600 * time.Millisecond)

	err := checkLength(dq, 1)
	if err != nil {
		t.Fatal(err)
	}
	x, ok := dq.Get()
	if !ok || x != second {
		t.Fatalf("expected %s, got %s", second, x)
	}

	fakeClock.Step(1 * time.Second)

	err = checkLength(dq, 1)
	if err != nil {
		t.Fatal(err)
	}
	x, ok = dq.Get()
	if !ok || x != first {
		t.Fatalf("expected %s, got %s", first, x)
	}
}

// TestAddAfterSameItemKeepsEarlierDeadline tests that adding an item that is
// already waiting keeps a single entry with the earlier deadline.
func TestAddAfterSameItemKeepsEarlierDeadline(t *testing.T) {
	fakeClock := fakeclock.NewFakeClock(time.Now())
	dq := NewDelayingQueue[string](fakeClock)

	dq.AddAfter("foo", 2*time.Second)
	dq.AddAfter("foo", 1*time.Second)
	dq.AddAfter("foo", 3*time.Second)
	dq.AddAfter("bar", 4*time.Second)

	fakeClock.Step(1500 * time.Millisecond)
	err := checkLength(dq, 1)
	if err != nil {
		t.Fatal(err)
	}
	x, ok := dq.Get()
	if !ok || x != "foo" {
		t.Fatalf("expected foo, got %s", x)
	}

	fakeClock.Step(3 * time.Second)
	err = checkLength(dq, 1)
	if err != nil {
		t.Fatal(err)
	}
	x, ok = dq.Get()
	if !ok || x != "bar" {
		t.Fatalf("expected bar, got %s", x)
	}
	err = checkIncreased(dq)
	if err != nil {
		t.Fatal(err)
	}
}

type length interface {
	Len() int
}

// checkLength checks whether the delay queue has the expected number of elements.
// The check action is supposed to be instantaneous.
// However, in order to reserve time for the internal synchronization of the delay queue itself,
// we perform the check in a polling manner and make it subject to a very short timeout(0.1s), the reserved time.
func checkLength(q length, l int) error {
	return wait.Poll(context.TODO(), func(ctx context.Context) (done bool, err error) {
		if q.Len() == l {
			return true, nil
		}
		return false, nil
	}, wait.WithInterval(1*time.Millisecond), wait.WithTimeout(100*time.Millisecond))
}

// checkIncreased returns an error when the length of the delay queue is increased
// within a very short time period (0.1s).
// That time period is a reserved time for the internal synchronization of the delay queue itself.
// In addition, to accelerate the check progress, we perform the check in a polling manner (every 1ms)
// during the waiting time.
func checkIncreased(q length) error {
	curLen := q.Len()

	err := wait.Poll(context.TODO(), func(ctx context.Context) (done bool, err error) {
		if q.Len()-curLen > 0 {
			return true, fmt.Errorf("the queue should not increase")
		}
		return false, nil
	}, wait.WithInterval(1*time.Millisecond), wait.WithTimeout(100*time.Millisecond))

	// When the returned error is context.DeadlineExceeded,
	// it means that the queue has not increased after the reserved time, which is expected
	if errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}
