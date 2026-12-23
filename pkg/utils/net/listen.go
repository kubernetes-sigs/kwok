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

package net

import (
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"sync"
)

// failureModeAll succeeds when at least one address in the group binds.
// failureModeAny fails when any address in the group does not bind.
// kubectl port-forward uses "all" for localhost and "any" for an explicit IP.
const (
	failureModeAll = "all"
	failureModeAny = "any"
)

type listenAddress struct {
	address     string
	network     string
	failureMode string
}

// Listen listens on addresses the way kubectl port-forward --address does.
// localhost listens on 127.0.0.1 and ::1 and succeeds when either binds.
// Any other value must be an IP and must bind.
func Listen(addresses []string, port uint32) (net.Listener, error) {
	parsed, err := parseListenAddresses(addresses)
	if err != nil {
		return nil, err
	}

	portText := strconv.FormatUint(uint64(port), 10)
	listeners := make([]net.Listener, 0, len(parsed))
	var listenErrs []error
	allBound := 0
	allFailed := 0
	anyFailed := 0
	for _, addr := range parsed {
		listener, err := net.Listen(addr.network, net.JoinHostPort(addr.address, portText))
		if err != nil {
			listenErrs = append(listenErrs, fmt.Errorf("unable to create listener: Error %s", err))
			if addr.failureMode == failureModeAll {
				allFailed++
			} else {
				anyFailed++
			}
			continue
		}
		listeners = append(listeners, listener)
		if addr.failureMode == failureModeAll {
			allBound++
		}
	}
	if (allBound == 0 && allFailed > 0) || anyFailed > 0 {
		for _, listener := range listeners {
			_ = listener.Close()
		}
		return nil, fmt.Errorf("listeners failed to create with the following errors: %v", listenErrs)
	}
	if len(listeners) == 1 {
		return listeners[0], nil
	}
	return newMultiListener(listeners), nil
}

func parseListenAddresses(addresses []string) ([]listenAddress, error) {
	if len(addresses) == 0 {
		return nil, errors.New("you must specify at least 1 address")
	}

	parsed := make(map[string]listenAddress, len(addresses))
	for _, address := range addresses {
		if address == "localhost" {
			if _, exists := parsed[LocalAddress]; !exists {
				parsed[LocalAddress] = listenAddress{address: LocalAddress, network: "tcp4", failureMode: failureModeAll}
			}
			if _, exists := parsed["::1"]; !exists {
				parsed["::1"] = listenAddress{address: "::1", network: "tcp6", failureMode: failureModeAll}
			}
			continue
		}
		ip := net.ParseIP(address)
		if ip == nil {
			return nil, fmt.Errorf("%s is not a valid IP", address)
		}
		network := "tcp6"
		if ip.To4() != nil {
			network = "tcp4"
		}
		// An explicit IP overwrites localhost and must bind.
		parsed[address] = listenAddress{address: address, network: network, failureMode: failureModeAny}
	}

	out := make([]listenAddress, 0, len(parsed))
	for _, addr := range parsed {
		out = append(out, addr)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].address < out[j].address })
	return out, nil
}

// multiListener accepts from every listener passed to Listen.
type multiListener struct {
	listeners []net.Listener
	conns     chan net.Conn
	done      chan struct{}
	closeOnce sync.Once
}

func newMultiListener(listeners []net.Listener) net.Listener {
	m := &multiListener{
		listeners: listeners,
		conns:     make(chan net.Conn),
		done:      make(chan struct{}),
	}
	var wg sync.WaitGroup
	wg.Add(len(listeners))
	for _, listener := range listeners {
		go func(listener net.Listener) {
			defer wg.Done()
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				select {
				case m.conns <- conn:
				case <-m.done:
					_ = conn.Close()
					return
				}
			}
		}(listener)
	}
	go func() {
		wg.Wait()
		close(m.conns)
	}()
	return m
}

func (m *multiListener) Accept() (net.Conn, error) {
	conn, ok := <-m.conns
	if !ok {
		return nil, net.ErrClosed
	}
	return conn, nil
}

func (m *multiListener) Close() error {
	m.closeOnce.Do(func() {
		close(m.done)
	})
	var err error
	for _, listener := range m.listeners {
		if closeErr := listener.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}
	return err
}

func (m *multiListener) Addr() net.Addr {
	return m.listeners[0].Addr()
}
