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
	"os"
	"sort"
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

// Verdict is the outcome of the comparison of one step.
type Verdict string

const (
	// Pass means the step is not slower than the limit.
	Pass Verdict = "pass"
	// Fail means the step is slower than the limit or failed in the run under test.
	Fail Verdict = "fail"
	// Inconclusive means no run on the base revision gave a usable time.
	Inconclusive Verdict = "inconclusive"
)

// StepReport is the comparison of one step over all pairs.
type StepReport struct {
	Step    string
	Ratios  []float64
	Median  float64 // 0 when no ratio was computed
	Verdict Verdict
	Reason  string
}

// Compare compares each step of the pairs. For every pair the ratio is the time of the run
// under test divided by the time of the base run. A step fails when its median ratio is
// over limit, or when it failed in a run under test whose base run succeeded. A pair whose
// base run failed is not used, and a step without any usable pair is inconclusive.
func Compare(pairs []Pair, limit float64) []StepReport {
	var reports []StepReport
	for _, step := range stepNames(pairs) {
		reports = append(reports, compareStep(pairs, step, limit))
	}
	return reports
}

func compareStep(pairs []Pair, step string, limit float64) StepReport {
	report := StepReport{Step: step}
	for _, pair := range pairs {
		base, ok := findStep(pair.Base, step)
		if !ok || !base.OK || base.Seconds <= 0 {
			continue
		}
		pr, ok := findStep(pair.PR, step)
		if !ok || !pr.OK {
			report.Verdict = Fail
			report.Reason = "the step failed or did not run in the run under test"
			return report
		}
		report.Ratios = append(report.Ratios, pr.Seconds/base.Seconds)
	}

	if len(report.Ratios) == 0 {
		report.Verdict = Inconclusive
		report.Reason = "no base run gave a time"
		return report
	}

	report.Median = median(report.Ratios)
	report.Verdict = Pass
	if report.Median > limit {
		report.Verdict = Fail
		report.Reason = fmt.Sprintf("median ratio %.2f is over the limit %.2f", report.Median, limit)
	}
	return report
}

// Failed reports whether any step failed.
func Failed(reports []StepReport) bool {
	for _, r := range reports {
		if r.Verdict == Fail {
			return true
		}
	}
	return false
}

// Format returns the reports as a Markdown table.
func Format(reports []StepReport) string {
	var b strings.Builder
	b.WriteString("| Step | Ratios (run under test / base) | Median | Result |\n")
	b.WriteString("|---|---|---|---|\n")
	for _, r := range reports {
		ratios := make([]string, 0, len(r.Ratios))
		for _, ratio := range r.Ratios {
			ratios = append(ratios, fmt.Sprintf("%.2f", ratio))
		}
		median := "-"
		if r.Median != 0 {
			median = fmt.Sprintf("%.2f", r.Median)
		}
		result := string(r.Verdict)
		if r.Reason != "" {
			result += ": " + r.Reason
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", r.Step, strings.Join(ratios, ", "), median, result)
	}
	return b.String()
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

func findStep(results []Result, step string) (Result, bool) {
	return slices.Find(results, func(r Result) bool { return r.Step == step })
}

func median(values []float64) float64 {
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}
