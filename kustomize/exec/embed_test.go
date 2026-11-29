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

// Package exec_test tests the default exec rules.
package exec_test

import (
	"testing"

	defaultexec "sigs.k8s.io/kwok/kustomize/exec"
	"sigs.k8s.io/kwok/pkg/apis/internalversion"
	"sigs.k8s.io/kwok/pkg/config"
)

func TestDefaultClusterExec(t *testing.T) {
	got, err := config.UnmarshalWithType[*internalversion.ClusterExec, string](defaultexec.DefaultClusterExec)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got.Spec.Selector != nil {
		t.Errorf("expected the rule to select every pod, got selector %v", got.Spec.Selector)
	}
	if len(got.Spec.Execs) != 1 {
		t.Fatalf("expected 1 exec target, got %d", len(got.Spec.Execs))
	}
	target := got.Spec.Execs[0]
	if len(target.Containers) != 0 {
		t.Errorf("expected the target to cover every container, got %v", target.Containers)
	}
	if target.Local == nil {
		t.Errorf("expected a local exec target")
	}
}
