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
	"os"

	"sigs.k8s.io/kwok/test/e2e/benchcmp"
)

func main() {
	name := flag.String("name", "benchmark", "name of the benchmark, used as the title")
	limit := flag.Float64("ratio", 1.5, "a step fails when its median time is over this many times the time of the base")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s [--name <name>] [--ratio <ratio>] <base.json> <pr.json> [<base.json> <pr.json>...]\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()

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

	reports := benchcmp.Compare(pairs, *limit)
	if len(reports) == 0 {
		fmt.Fprintf(os.Stderr, "%s: no step has a result, so nothing was compared\n", *name)
		os.Exit(1)
	}
	fmt.Printf("### %s (limit %.2f times the base)\n\n%s", *name, *limit, benchcmp.Format(reports))

	for _, r := range reports {
		if r.Verdict == benchcmp.Inconclusive {
			fmt.Fprintf(os.Stderr, "::warning::%s: step %s is inconclusive, %s\n", *name, r.Step, r.Reason)
		}
	}
	if benchcmp.Failed(reports) {
		os.Exit(1)
	}
}
