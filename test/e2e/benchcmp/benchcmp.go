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

// Package benchcmp records the time of each benchmark step and compares the steps
// of a run on the base revision with a run on the revision under test.
package benchcmp

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	stdslices "slices"
	"strings"

	"sigs.k8s.io/kwok/pkg/utils/slices"
)

// ResultFileEnv is the environment variable with the file where the benchmark appends its results.
const ResultFileEnv = "BENCHMARK_RESULT"

// Result is the result of one step of a benchmark run, as one JSON line of the result file.
type Result struct {
	Step    string  `json:"step"`
	Seconds float64 `json:"seconds"`
	OK      bool    `json:"ok"`
}

// Append adds the result to the file. It does nothing when the file name is empty.
func Append(file string, r Result) error {
	if file == "" {
		return nil
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer func() {
		_ = f.Close()
	}()
	return json.NewEncoder(f).Encode(r)
}

// Read returns the results of the file. A file that does not exist has no results.
func Read(file string) ([]Result, error) {
	f, err := os.Open(file)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer func() {
		_ = f.Close()
	}()

	var results []Result
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var r Result
		if err := json.Unmarshal(scanner.Bytes(), &r); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		results = append(results, r)
	}
	return results, scanner.Err()
}

// Pair is a run on the base revision and a run on the revision under test that ran next to each other.
type Pair struct {
	Base []Result
	PR   []Result
}

// Limits are how many times slower than the base a step can be.
type Limits struct {
	// Best is the limit of the fastest run under test against the fastest base run.
	// Noise nearly always makes a run slower, so it catches a steady regression.
	Best float64
	// Worst is the limit of the slowest run under test against the slowest base run.
	// It catches a step that is only sometimes slow.
	Worst float64
}

// Verdict is the outcome of the comparison of one step.
type Verdict string

const (
	// Pass means the step is not slower than the limits.
	Pass Verdict = "pass"
	// Fail means the step is slower than a limit or did not complete in the runs under test.
	Fail Verdict = "fail"
	// Inconclusive means no run on the base revision gave a usable time.
	Inconclusive Verdict = "inconclusive"
)

// Status tells how a step ended in one run.
type Status string

const (
	// Completed means the step ended with a usable time.
	Completed Status = "completed"
	// Failed means the step ran and failed.
	Failed Status = "failed"
	// Missing means the run has no result for the step.
	Missing Status = "missing"
)

// Run is one run of a step.
type Run struct {
	Seconds float64
	Status  Status
}

// StepReport is the comparison of one step. Base and PR have one run for each pair, in the order of the pairs.
type StepReport struct {
	Step        string
	Base, PR    []Run
	Best, Worst float64 // 0 when no ratio was computed
	Verdict     Verdict
	Reason      string
}

// Compare compares each step of the pairs. The best ratio is the fastest run under test divided by
// the fastest base run, and the worst ratio is the slowest run under test divided by the slowest
// base run, both over the runs that completed. A step fails when it never completed in the runs
// under test, even if the base runs failed too, when it did not complete in a run under test whose
// base run completed it, or when a ratio is over its limit. A step is inconclusive when no base run
// completed it.
func Compare(pairs []Pair, limits Limits) []StepReport {
	var reports []StepReport
	for _, step := range stepNames(pairs) {
		reports = append(reports, compareStep(pairs, step, limits))
	}
	return reports
}

func compareStep(pairs []Pair, step string, limits Limits) StepReport {
	report := StepReport{Step: step}
	for _, pair := range pairs {
		report.Base = append(report.Base, runOf(pair.Base, step))
		report.PR = append(report.PR, runOf(pair.PR, step))
	}
	base := completed(report.Base)
	pr := completed(report.PR)

	if len(pr) == 0 {
		report.Verdict = Fail
		report.Reason = "the step never completed in the runs under test"
		return report
	}
	for i := range report.PR {
		if report.PR[i].Status != Completed && report.Base[i].Status == Completed {
			report.Verdict = Fail
			report.Reason = fmt.Sprintf("the step did not complete in run %d under test, where the base completed it", i+1)
			return report
		}
	}
	if len(base) == 0 {
		report.Verdict = Inconclusive
		report.Reason = "no base run completed the step"
		return report
	}

	report.Best = stdslices.Min(pr) / stdslices.Min(base)
	report.Worst = stdslices.Max(pr) / stdslices.Max(base)
	report.Verdict = Pass
	if report.Best > limits.Best {
		report.Verdict = Fail
		report.Reason = fmt.Sprintf("best ratio %.2f is over the limit %.2f", report.Best, limits.Best)
	}
	if report.Worst > limits.Worst {
		report.Verdict = Fail
		if report.Reason != "" {
			report.Reason += ", "
		}
		report.Reason += fmt.Sprintf("worst ratio %.2f is over the limit %.2f", report.Worst, limits.Worst)
	}
	return report
}

func runOf(results []Result, step string) Run {
	r, ok := slices.Find(results, func(r Result) bool { return r.Step == step })
	switch {
	case !ok:
		return Run{Status: Missing}
	case !r.OK || r.Seconds <= 0 || math.IsNaN(r.Seconds) || math.IsInf(r.Seconds, 0):
		return Run{Seconds: r.Seconds, Status: Failed}
	}
	return Run{Seconds: r.Seconds, Status: Completed}
}

// completed returns the times of the runs that completed.
func completed(runs []Run) []float64 {
	return slices.FilterAndMap(runs, func(r Run) (float64, bool) { return r.Seconds, r.Status == Completed })
}

// HasFailed reports whether any step failed.
func HasFailed(reports []StepReport) bool {
	return stdslices.ContainsFunc(reports, func(r StepReport) bool { return r.Verdict == Fail })
}

// Compared reports whether any step was compared with the base, so a case whose steps are all
// inconclusive does not pass.
func Compared(reports []StepReport) bool {
	return stdslices.ContainsFunc(reports, func(r StepReport) bool { return r.Verdict != Inconclusive })
}

// Format returns the reports as a Markdown table with the time of every run.
func Format(reports []StepReport) string {
	var b strings.Builder
	b.WriteString("| Step | Base runs (s) | Runs under test (s) | Best | Worst | Result |\n")
	b.WriteString("|---|---|---|---|---|---|\n")
	for _, r := range reports {
		best, worst := "-", "-"
		if r.Best != 0 {
			best = fmt.Sprintf("%.2f", r.Best)
		}
		if r.Worst != 0 {
			worst = fmt.Sprintf("%.2f", r.Worst)
		}
		result := string(r.Verdict)
		if r.Reason != "" {
			result += ": " + r.Reason
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", r.Step, formatRuns(r.Base), formatRuns(r.PR), best, worst, result)
	}
	return b.String()
}

func formatRuns(runs []Run) string {
	cells := make([]string, 0, len(runs))
	for _, r := range runs {
		switch r.Status {
		case Completed:
			cells = append(cells, fmt.Sprintf("%.2f", r.Seconds))
		case Failed:
			cells = append(cells, fmt.Sprintf("%.2f (failed)", r.Seconds))
		default:
			cells = append(cells, "(missing)")
		}
	}
	return strings.Join(cells, ", ")
}

func stepNames(pairs []Pair) []string {
	var names []string
	seen := map[string]bool{}
	add := func(results []Result) {
		for _, r := range results {
			if !seen[r.Step] {
				seen[r.Step] = true
				names = append(names, r.Step)
			}
		}
	}
	for _, pair := range pairs {
		add(pair.Base)
		add(pair.PR)
	}
	return names
}
