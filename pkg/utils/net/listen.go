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
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"sigs.k8s.io/kwok/pkg/log"
)

// failureModeAll succeeds when at least one address in the group binds.
// failureModeAny fails when any address in the group does not bind.
// kubectl port-forward uses "all" for localhost and "any" for an explicit IP.
const (
	failureModeAll = "all"
	failureModeAny = "any"

	// networkClosedError is the accept error kubectl ignores while shutting down.
	networkClosedError = "use of closed network connection"
)

type listenAddress struct {
	address     string
	network     string
	failureMode string
}

// Listen listens on addresses the way kubectl port-forward --address does.
// localhost listens on 127.0.0.1 and ::1 and succeeds when either binds.
// Any other value must be an IP and must bind.
// bound is every host:port that accepted a listener. skipped is set when
// localhost binds one address and not the other. A port of 0 reuses the port
// from the first successful bind.
func Listen(ctx context.Context, addresses []string, port uint32) (net.Listener, []string, []error, error) {
	parsed, err := parseListenAddresses(addresses)
	if err != nil {
		return nil, nil, nil, err
	}

	listenPort := port
	listeners := make([]net.Listener, 0, len(parsed))
	bound := make([]string, 0, len(parsed))
	var listenErrs []error
	allBound := 0
	allFailed := 0
	anyFailed := 0
	for _, addr := range parsed {
		portText := strconv.FormatUint(uint64(listenPort), 10)
		listener, err := net.Listen(addr.network, net.JoinHostPort(addr.address, portText))
		if err != nil {
			listenErrs = append(listenErrs, fmt.Errorf("unable to create listener: Error %w", err))
			if addr.failureMode == failureModeAll {
				allFailed++
			} else {
				anyFailed++
			}
			continue
		}
		if listenPort == 0 {
			tcpAddr, ok := listener.Addr().(*net.TCPAddr)
			if !ok {
				_ = listener.Close()
				closeListeners(listeners)
				return nil, nil, nil, fmt.Errorf("listener address is %T", listener.Addr())
			}
			listenPort = uint32(tcpAddr.Port)
			portText = strconv.FormatUint(uint64(listenPort), 10)
		}
		bound = append(bound, net.JoinHostPort(addr.address, portText))
		listeners = append(listeners, listener)
		if addr.failureMode == failureModeAll {
			allBound++
		}
	}
	if (allBound == 0 && allFailed > 0) || anyFailed > 0 {
		closeListeners(listeners)
		return nil, nil, nil, errors.Join(listenErrs...)
	}

	var ln net.Listener
	if len(listeners) == 1 {
		ln = listeners[0]
	} else {
		ln = newMultiListener(ctx, listeners)
	}
	return ln, bound, listenErrs, nil
}

// LogForwarding logs each bound address the way kubectl port-forward does.
// A skipped localhost address is logged too, unless the host has no such
// address. ::1 fails that way on a machine without IPv6, and kubectl stays quiet.
func LogForwarding(ctx context.Context, bound []string, skipped []error, targetPort uint64) {
	logger := log.FromContext(ctx)
	for _, address := range bound {
		logger.Info(fmt.Sprintf("Forwarding from %s -> %d", address, targetPort))
	}
	for _, err := range skipped {
		if listenAddressMissing(err) {
			continue
		}
		logger.Warn("skipping listen address",
			"err", err,
		)
	}
}

// listenAddressMissing reports a bind that failed because the address is not
// on this host, such as ::1 when IPv6 is disabled.
func listenAddressMissing(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case syscall.EADDRNOTAVAIL, syscall.EAFNOSUPPORT, syscall.EPROTONOSUPPORT:
		return true
	}
	// Windows returns the socket error itself. These are WSAEPROTONOSUPPORT,
	// WSAEAFNOSUPPORT and WSAEADDRNOTAVAIL.
	switch uint(errno) {
	case 10043, 10047, 10049:
		return true
	}
	return false
}

func closeListeners(listeners []net.Listener) {
	for _, listener := range listeners {
		_ = listener.Close()
	}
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

func newMultiListener(ctx context.Context, listeners []net.Listener) net.Listener {
	logger := log.FromContext(ctx)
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
					if !strings.Contains(strings.ToLower(err.Error()), networkClosedError) {
						logger.Error("Error accepting connection",
							"err", err,
							"address", listener.Addr().String(),
						)
					}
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
