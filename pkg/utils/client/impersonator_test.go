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

package client

import (
	"fmt"
	"sync"
	"testing"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestImpersonateFromManyGoroutines(t *testing.T) {
	c := &clientset{
		restConfig:                &rest.Config{},
		impersonationDynamicCache: map[string]dynamic.Interface{},
		impersonationTypedCache:   map[string]kubernetes.Interface{},
	}

	typedClients := make([]kubernetes.Interface, 16)
	dynamicClients := make([]dynamic.Interface, 16)
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			conf := rest.ImpersonationConfig{UserName: fmt.Sprintf("user-%d", i%4)}
			var err error
			if typedClients[i], err = c.ImpersonateTyped(conf); err != nil {
				t.Error(err)
			}
			if dynamicClients[i], err = c.ImpersonateDynamic(conf); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()

	for i := range 16 {
		if typedClients[i] != typedClients[i%4] || dynamicClients[i] != dynamicClients[i%4] {
			t.Errorf("call %d did not get the cached clients of user-%d", i, i%4)
		}
	}
	if typed, dyn := len(c.impersonationTypedCache), len(c.impersonationDynamicCache); typed != 4 || dyn != 4 {
		t.Errorf("cached %d typed and %d dynamic clients, want 4 and 4", typed, dyn)
	}
}
