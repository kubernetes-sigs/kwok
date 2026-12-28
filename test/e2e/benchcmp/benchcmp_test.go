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
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func ok(step string, seconds float64) Result {
	return Result{Step: step, Seconds: seconds, OK: true}
}

func failed(step string, seconds float64) Result {
	return Result{Step: step, Seconds: seconds}
}

var testLimits = Limits{Best: 1.2, Worst: 1.5}

func pair(base, pr Result) Pair {
	return Pair{Base: []Result{base}, PR: []Result{pr}}
}

func TestCompare(t *testing.T) {
	tests := []struct {
		name   string
		pairs  []Pair
		want   Verdict
		reason string
	}{
		{
			name:  "same time",
			pairs: []Pair{pair(ok("s", 10), ok("s", 10))},
			want:  Pass,
		},
		{
			name: "one run is slower than the best limit and the worst limit allows it",
			pairs: []Pair{
				pair(ok("s", 10), ok("s", 10)),
				pair(ok("s", 10), ok("s", 14)),
			},
			want: Pass,
		},
		{
			name: "a steady regression is over the best limit",
			pairs: []Pair{
				pair(ok("s", 10), ok("s", 13)),
				pair(ok("s", 10), ok("s", 13)),
			},
			want:   Fail,
			reason: "best ratio 1.30",
		},
		{
			name: "one slow run is over the worst limit and the best run hides it",
			pairs: []Pair{
				pair(ok("s", 10), ok("s", 10)),
				pair(ok("s", 10), ok("s", 11)),
				pair(ok("s", 10), ok("s", 40)),
			},
			want:   Fail,
			reason: "worst ratio 4.00",
		},
		{
			name: "a slow base run does not fail the run under test",
			pairs: []Pair{
				pair(ok("s", 10), ok("s", 10)),
				pair(ok("s", 30), ok("s", 12)),
			},
			want: Pass,
		},
		{
			name: "both limits are over",
			pairs: []Pair{
				pair(ok("s", 10), ok("s", 13)),
				pair(ok("s", 10), ok("s", 20)),
			},
			want:   Fail,
			reason: "best ratio 1.30 is over the limit 1.20, worst ratio 2.00",
		},
		{
			name:  "base failed",
			pairs: []Pair{pair(failed("s", 300), ok("s", 10))},
			want:  Inconclusive,
		},
		{
			name:  "base did not run",
			pairs: []Pair{{PR: []Result{ok("s", 10)}}},
			want:  Inconclusive,
		},
		{
			name:   "base and run under test failed",
			pairs:  []Pair{pair(failed("s", 300), failed("s", 300))},
			want:   Fail,
			reason: "never completed",
		},
		{
			name: "run under test never completed the step and the base failed in another pair",
			pairs: []Pair{
				pair(failed("s", 300), failed("s", 300)),
				pair(ok("s", 10), failed("s", 300)),
			},
			want:   Fail,
			reason: "never completed",
		},
		{
			name: "run under test failed once where its base completed",
			pairs: []Pair{
				pair(ok("s", 10), ok("s", 10)),
				pair(ok("s", 10), failed("s", 300)),
			},
			want:   Fail,
			reason: "run 2 under test",
		},
		{
			name: "run under test failed once where its base failed too",
			pairs: []Pair{
				pair(ok("s", 10), ok("s", 10)),
				pair(failed("s", 300), failed("s", 300)),
			},
			want: Pass,
		},
		{
			name:   "run under test did not run the step",
			pairs:  []Pair{{Base: []Result{ok("s", 10)}}},
			want:   Fail,
			reason: "never completed",
		},
		{
			name: "a failed base run is not used for the ratios",
			pairs: []Pair{
				pair(failed("s", 300), ok("s", 11)),
				pair(ok("s", 10), ok("s", 10)),
			},
			want: Pass,
		},
		{
			name:   "a time of zero is not a completed run",
			pairs:  []Pair{pair(ok("s", 10), ok("s", 0))},
			want:   Fail,
			reason: "never completed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reports := Compare(tt.pairs, testLimits)
			if len(reports) != 1 {
				t.Fatalf("got %d reports, want 1", len(reports))
			}
			if reports[0].Verdict != tt.want {
				t.Fatalf("verdict = %s (%s), want %s", reports[0].Verdict, reports[0].Reason, tt.want)
			}
			if !strings.Contains(reports[0].Reason, tt.reason) {
				t.Fatalf("reason = %q, want it to contain %q", reports[0].Reason, tt.reason)
			}
			if HasFailed(reports) != (tt.want == Fail) {
				t.Fatalf("HasFailed() = %v for verdict %s", HasFailed(reports), tt.want)
			}
		})
	}
}

func TestCompareRatios(t *testing.T) {
	reports := Compare([]Pair{
		pair(ok("s", 10), ok("s", 12)),
		pair(ok("s", 20), ok("s", 15)),
		pair(failed("s", 300), ok("s", 100)),
	}, Limits{Best: 100, Worst: 100})
	// The fastest runs are 12 and 10, and the slowest are 100 and 20.
	if got, want := reports[0].Best, 1.2; math.Abs(got-want) > 1e-9 {
		t.Errorf("best = %v, want %v", got, want)
	}
	if got, want := reports[0].Worst, 5.0; math.Abs(got-want) > 1e-9 {
		t.Errorf("worst = %v, want %v", got, want)
	}
}

func TestCompared(t *testing.T) {
	inconclusive := Compare([]Pair{pair(failed("a", 300), ok("a", 10)), pair(failed("b", 300), ok("b", 10))}, testLimits)
	if Compared(inconclusive) {
		t.Error("Compared() is true when every step is inconclusive")
	}
	mixed := Compare([]Pair{{
		Base: []Result{failed("a", 300), ok("b", 10)},
		PR:   []Result{ok("a", 10), ok("b", 10)},
	}}, testLimits)
	if !Compared(mixed) {
		t.Error("Compared() is false when one step was compared")
	}
}

func TestCompareStepsAreIndependent(t *testing.T) {
	reports := Compare([]Pair{{
		Base: []Result{ok("a", 10), ok("b", 10)},
		PR:   []Result{ok("a", 10), ok("b", 30)},
	}}, testLimits)
	got := []Verdict{reports[0].Verdict, reports[1].Verdict}
	if want := []Verdict{Pass, Fail}; !reflect.DeepEqual(got, want) {
		t.Fatalf("verdicts = %v, want %v", got, want)
	}
}

func TestFormatShowsEveryRun(t *testing.T) {
	out := Format(Compare([]Pair{
		pair(ok("s", 10), ok("s", 11)),
		pair(ok("s", 12.5), failed("s", 300)),
		{Base: []Result{ok("s", 10)}},
	}, testLimits))
	for _, want := range []string{"10.00, 12.50, 10.00", "11.00, 300.00 (failed), (missing)", "| Best | Worst |"} {
		if !strings.Contains(out, want) {
			t.Errorf("the table has no %q:\n%s", want, out)
		}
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
