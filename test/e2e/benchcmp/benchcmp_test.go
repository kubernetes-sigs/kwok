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

package benchcmp

import (
	"path/filepath"
	"reflect"
	"testing"
)

func ok(step string, seconds float64) Result {
	return Result{Step: step, Seconds: seconds, OK: true}
}

func failed(step string, seconds float64) Result {
	return Result{Step: step, Seconds: seconds}
}

func TestCompare(t *testing.T) {
	tests := []struct {
		name  string
		pairs []Pair
		want  Verdict
	}{
		{
			name:  "same time",
			pairs: []Pair{{Base: []Result{ok("s", 10)}, PR: []Result{ok("s", 10)}}},
			want:  Pass,
		},
		{
			name:  "slower but under the limit",
			pairs: []Pair{{Base: []Result{ok("s", 10)}, PR: []Result{ok("s", 14)}}},
			want:  Pass,
		},
		{
			name:  "slower than the limit",
			pairs: []Pair{{Base: []Result{ok("s", 10)}, PR: []Result{ok("s", 16)}}},
			want:  Fail,
		},
		{
			name: "one slow pair is hidden by the median",
			pairs: []Pair{
				{Base: []Result{ok("s", 10)}, PR: []Result{ok("s", 10)}},
				{Base: []Result{ok("s", 10)}, PR: []Result{ok("s", 11)}},
				{Base: []Result{ok("s", 10)}, PR: []Result{ok("s", 40)}},
			},
			want: Pass,
		},
		{
			name: "two slow pairs of three",
			pairs: []Pair{
				{Base: []Result{ok("s", 10)}, PR: []Result{ok("s", 10)}},
				{Base: []Result{ok("s", 10)}, PR: []Result{ok("s", 20)}},
				{Base: []Result{ok("s", 10)}, PR: []Result{ok("s", 20)}},
			},
			want: Fail,
		},
		{
			name:  "base failed",
			pairs: []Pair{{Base: []Result{failed("s", 300)}, PR: []Result{ok("s", 10)}}},
			want:  Inconclusive,
		},
		{
			name:  "base did not run",
			pairs: []Pair{{PR: []Result{ok("s", 10)}}},
			want:  Inconclusive,
		},
		{
			name:  "base and run under test failed",
			pairs: []Pair{{Base: []Result{failed("s", 300)}, PR: []Result{failed("s", 300)}}},
			want:  Inconclusive,
		},
		{
			name:  "run under test failed",
			pairs: []Pair{{Base: []Result{ok("s", 10)}, PR: []Result{failed("s", 300)}}},
			want:  Fail,
		},
		{
			name:  "run under test did not run the step",
			pairs: []Pair{{Base: []Result{ok("s", 10)}}},
			want:  Fail,
		},
		{
			name: "a pair with a failed base is skipped",
			pairs: []Pair{
				{Base: []Result{failed("s", 300)}, PR: []Result{ok("s", 100)}},
				{Base: []Result{ok("s", 10)}, PR: []Result{ok("s", 10)}},
			},
			want: Pass,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reports := Compare(tt.pairs, 1.5)
			if len(reports) != 1 {
				t.Fatalf("got %d reports, want 1", len(reports))
			}
			if reports[0].Verdict != tt.want {
				t.Fatalf("verdict = %s (%s), want %s", reports[0].Verdict, reports[0].Reason, tt.want)
			}
			if Failed(reports) != (tt.want == Fail) {
				t.Fatalf("Failed() = %v for verdict %s", Failed(reports), tt.want)
			}
		})
	}
}

func TestCompareStepsAreIndependent(t *testing.T) {
	reports := Compare([]Pair{{
		Base: []Result{ok("a", 10), ok("b", 10)},
		PR:   []Result{ok("a", 10), ok("b", 30)},
	}}, 1.5)
	got := []Verdict{reports[0].Verdict, reports[1].Verdict}
	if want := []Verdict{Pass, Fail}; !reflect.DeepEqual(got, want) {
		t.Fatalf("verdicts = %v, want %v", got, want)
	}
}

func TestMedian(t *testing.T) {
	if got := median([]float64{3, 1, 2}); got != 2 {
		t.Fatalf("median of three = %v, want 2", got)
	}
	if got := median([]float64{1, 4, 2, 3}); got != 2.5 {
		t.Fatalf("median of four = %v, want 2.5", got)
	}
}

func TestAppendAndRead(t *testing.T) {
	file := filepath.Join(t.TempDir(), "result.json")
	want := []Result{ok("a", 1.5), failed("b", 20)}
	for _, r := range want {
		if err := Append(file, r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Read(file)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Read() = %v, want %v", got, want)
	}

	if err := Append("", ok("c", 1)); err != nil {
		t.Fatalf("Append() with no file = %v, want nil", err)
	}
	got, err = Read(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil || got != nil {
		t.Fatalf("Read() of a missing file = %v, %v, want no results and no error", got, err)
	}
}
