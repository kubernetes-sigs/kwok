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

// Package main compares the benchmark results of the base revision with the revision under test.
package main

import (
	"flag"
	"fmt"
	"math"
	"os"

	"sigs.k8s.io/kwok/test/e2e/benchcmp"
)

func main() {
	name := flag.String("name", "benchmark", "name of the benchmark, used as the title")
	best := flag.Float64("best", 1.2, "a step fails when its fastest run is over this many times the fastest run of the base")
	worst := flag.Float64("worst", 1.5, "a step fails when its slowest run is over this many times the slowest run of the base")
	check := flag.Bool("check", false, "only check the limits, so a wrong limit fails before the benchmark runs")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s [--name <name>] [--best <ratio>] [--worst <ratio>] [--check | <base.json> <pr.json> [<base.json> <pr.json>...]]\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()

	if !validLimit(*best) || !validLimit(*worst) || *best > *worst {
		fmt.Fprintf(os.Stderr, "the limits must be over zero and the best limit not over the worst limit, got best %v and worst %v\n", *best, *worst)
		os.Exit(2)
	}
	if *check {
		return
	}

	files := flag.Args()
	if len(files) == 0 || len(files)%2 != 0 {
		flag.Usage()
		os.Exit(2)
	}

	pairs := make([]benchcmp.Pair, 0, len(files)/2)
	for i := 0; i < len(files); i += 2 {
		base, err := benchcmp.Read(files[i])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		pr, err := benchcmp.Read(files[i+1])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		pairs = append(pairs, benchcmp.Pair{Base: base, PR: pr})
	}

	reports := benchcmp.Compare(pairs, benchcmp.Limits{Best: *best, Worst: *worst})
	if len(reports) == 0 {
		fmt.Fprintf(os.Stderr, "%s: no step has a result, so nothing was compared\n", *name)
		os.Exit(1)
	}
	fmt.Printf("### %s (limit %.2f times the base for the best runs, %.2f for the worst runs)\n\n%s", *name, *best, *worst, benchcmp.Format(reports))

	for _, r := range reports {
		if r.Verdict == benchcmp.Inconclusive {
			fmt.Fprintf(os.Stderr, "::warning::%s: step %s is inconclusive, %s\n", *name, r.Step, r.Reason)
		}
	}
	if benchcmp.HasFailed(reports) {
		os.Exit(1)
	}
	if !benchcmp.Compared(reports) {
		fmt.Fprintf(os.Stderr, "%s: every step is inconclusive, so nothing was compared\n", *name)
		os.Exit(1)
	}
}

func validLimit(limit float64) bool {
	return limit > 0 && !math.IsNaN(limit) && !math.IsInf(limit, 0)
}
