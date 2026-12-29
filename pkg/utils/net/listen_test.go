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
	"bytes"
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"sigs.k8s.io/kwok/pkg/log"
)

func TestListenLocalhost(t *testing.T) {
	port := freePort(t)
	listener, _, _, err := Listen(context.Background(), []string{"localhost"}, port)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = listener.Close() }()

	mustDial(t, net.JoinHostPort(LocalAddress, fmt.Sprint(port)))
	if loopbackIPv6() {
		mustDial(t, net.JoinHostPort("::1", fmt.Sprint(port)))
	}
	if ip := nonLoopbackIPv4(); ip != nil {
		mustNotDial(t, net.JoinHostPort(ip.String(), fmt.Sprint(port)))
	}
}

func TestListenAllInterfaces(t *testing.T) {
	ip := nonLoopbackIPv4()
	if ip == nil {
		t.Skip("no non-loopback IPv4 address")
	}
	port := freePort(t)
	listener, _, _, err := Listen(context.Background(), []string{PublicAddress}, port)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = listener.Close() }()

	mustDial(t, net.JoinHostPort(ip.String(), fmt.Sprint(port)))
}

func TestListenExplicitLoopbackIsIPv4Only(t *testing.T) {
	if !loopbackIPv6() {
		t.Skip("no IPv6 loopback")
	}
	port := freePort(t)
	listener, _, _, err := Listen(context.Background(), []string{LocalAddress}, port)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = listener.Close() }()

	mustDial(t, net.JoinHostPort(LocalAddress, fmt.Sprint(port)))
	mustNotDial(t, net.JoinHostPort("::1", fmt.Sprint(port)))
}

func TestListenRejectsName(t *testing.T) {
	_, _, _, err := Listen(context.Background(), []string{"example.com"}, 0)
	if err == nil || !strings.Contains(err.Error(), "example.com is not a valid IP") {
		t.Fatalf("Listen error = %v", err)
	}
}

func TestListenRequiresAddress(t *testing.T) {
	_, _, _, err := Listen(context.Background(), nil, 0)
	if err == nil || !strings.Contains(err.Error(), "at least 1 address") {
		t.Fatalf("Listen error = %v", err)
	}
}

func TestListenAnyAddressFailureClosesPartial(t *testing.T) {
	port := freePort(t)
	_, _, _, err := Listen(context.Background(), []string{LocalAddress, "192.0.2.1"}, port)
	if err == nil {
		t.Fatal("Listen succeeded, want failure")
	}
	mustNotDial(t, net.JoinHostPort(LocalAddress, fmt.Sprint(port)))
}

func TestListenPortZeroUsesTheSamePort(t *testing.T) {
	if !loopbackIPv6() {
		t.Skip("no IPv6 loopback")
	}
	listener, bound, skipped, err := Listen(context.Background(), []string{"localhost"}, 0)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = listener.Close() }()
	if len(skipped) != 0 {
		t.Fatalf("skipped = %v", skipped)
	}
	if len(bound) != 2 {
		t.Fatalf("bound = %v", bound)
	}
	_, port4, err := net.SplitHostPort(bound[0])
	if err != nil {
		t.Fatal(err)
	}
	_, port6, err := net.SplitHostPort(bound[1])
	if err != nil {
		t.Fatal(err)
	}
	if port4 != port6 || port4 == "0" {
		t.Fatalf("bound ports = %s and %s", port4, port6)
	}
	mustDial(t, bound[0])
	mustDial(t, bound[1])
}

func TestListenLocalhostReportsSkippedAddress(t *testing.T) {
	if !loopbackIPv6() {
		t.Skip("no IPv6 loopback")
	}
	port := freePort(t)
	held, err := net.Listen("tcp4", net.JoinHostPort(LocalAddress, strconv.FormatUint(uint64(port), 10)))
	if err != nil {
		t.Fatalf("hold %s: %v", LocalAddress, err)
	}
	defer func() { _ = held.Close() }()

	listener, bound, skipped, err := Listen(context.Background(), []string{"localhost"}, port)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = listener.Close() }()
	if len(skipped) == 0 {
		t.Fatal("skipped is empty")
	}
	if len(bound) != 1 || !strings.Contains(bound[0], "::1") {
		t.Fatalf("bound = %v", bound)
	}
	mustDial(t, net.JoinHostPort("::1", strconv.FormatUint(uint64(port), 10)))
}

func TestLogForwardingIgnoresMissingAddress(t *testing.T) {
	var buf bytes.Buffer
	ctx := log.NewContext(context.Background(), log.NewLogger(&buf, log.LevelInfo))
	skipped := fmt.Errorf("unable to create listener: Error %w", &net.OpError{
		Op:  "listen",
		Net: "tcp6",
		Err: syscall.EADDRNOTAVAIL,
	})
	LogForwarding(ctx, []string{"127.0.0.1:8080"}, []error{skipped}, 10247)
	got := buf.String()
	if strings.Contains(got, "skipping") {
		t.Fatalf("logged a missing address: %s", got)
	}
	if !strings.Contains(got, "Forwarding from 127.0.0.1:8080 -> 10247") {
		t.Fatalf("log = %s", got)
	}
}

func TestLogForwardingWarnsWhenAddressInUse(t *testing.T) {
	var buf bytes.Buffer
	ctx := log.NewContext(context.Background(), log.NewLogger(&buf, log.LevelInfo))
	skipped := fmt.Errorf("unable to create listener: Error %w", &net.OpError{
		Op:  "listen",
		Net: "tcp4",
		Err: syscall.EADDRINUSE,
	})
	LogForwarding(ctx, []string{"[::1]:8080"}, []error{skipped}, 10247)
	if !strings.Contains(buf.String(), "skipping listen address") {
		t.Fatalf("log = %s", buf.String())
	}
}

func TestListenAddressMissing(t *testing.T) {
	missing := []error{
		syscall.EADDRNOTAVAIL,
		syscall.EAFNOSUPPORT,
		syscall.EPROTONOSUPPORT,
		syscall.Errno(10047),
		fmt.Errorf("unable to create listener: Error %w", &net.OpError{Err: syscall.EAFNOSUPPORT}),
	}
	for _, err := range missing {
		if !listenAddressMissing(err) {
			t.Errorf("listenAddressMissing(%v) = false", err)
		}
	}
	if listenAddressMissing(syscall.EADDRINUSE) {
		t.Fatal("address in use was treated as a missing address")
	}
}

func freePort(t *testing.T) uint32 {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := uint32(listener.Addr().(*net.TCPAddr).Port)
	_ = listener.Close()
	return port
}

func mustDial(t *testing.T, address string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", address, err)
	}
	_ = conn.Close()
}

func mustNotDial(t *testing.T, address string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err == nil {
		_ = conn.Close()
		t.Fatalf("dial %s succeeded", address)
	}
}

func loopbackIPv6() bool {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		return false
	}
	_ = listener.Close()
	return true
}

func nonLoopbackIPv4() net.IP {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok || ipNet.IP.IsLoopback() {
			continue
		}
		if ip := ipNet.IP.To4(); ip != nil {
			return ip
		}
	}
	return nil
}
