// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package object

import (
	"context"
	"net"
	"sync"
	"testing"
)

func TestDatastoreOptions_ZTDialerZeroDNS(t *testing.T) {
	// Non-ZT addresses keep stdlib DialContext == nil.
	nonZT := datastoreOptions("127.0.0.1:9000", "hanzo", "default", "")
	if nonZT.DialContext != nil {
		t.Fatal("expected nil DialContext for non-ZT address")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	var (
		mu     sync.Mutex
		dialed []string
	)
	RegisterDatastoreZTDialer(func(ctx context.Context, service string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, service)
		mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
	})
	t.Cleanup(func() { RegisterDatastoreZTDialer(nil) })

	for _, raw := range []string{"datastore.zt:9010", "datastore.zt", "zt://datastore", "tcp://datastore.zt:9010"} {
		opts := datastoreOptions(raw, "hanzo", "default", "")
		if opts.DialContext == nil {
			t.Fatalf("datastoreOptions(%q): expected non-nil DialContext", raw)
		}
		if len(opts.Addr) != 1 || opts.Addr[0] != "datastore.zt:9010" {
			t.Fatalf("datastoreOptions(%q): Addr = %v, want [datastore.zt:9010]", raw, opts.Addr)
		}
		conn, err := opts.DialContext(context.Background(), opts.Addr[0])
		if err != nil {
			t.Fatalf("DialContext(%q): %v", raw, err)
		}
		_ = conn.Close()
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 4 {
		t.Fatalf("expected 4 ZT dials, got %v", dialed)
	}
	for _, svc := range dialed {
		if svc != "datastore" {
			t.Fatalf("dialed service = %q, want datastore", svc)
		}
	}
}
