// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package upstream

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestEgressTransportHTTPDotZT(t *testing.T) {
	t.Cleanup(func() { RegisterZTDialer(nil) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()
	srvAddr := srv.Listener.Addr().String()

	client := &http.Client{Transport: EgressTransport(&http.Transport{DisableKeepAlives: true})}

	// 1. Fails closed without a registered ZT dialer.
	RegisterZTDialer(nil)
	req, _ := http.NewRequest(http.MethodPost, "http://kai.zt:8087/v1/decisions", strings.NewReader(`{}`))
	if _, err := client.Do(req); err == nil {
		t.Fatal("expected error for http://kai.zt:8087 without registered ZT dialer")
	}

	// 2. Routes http://kai.zt:8087 over registered ZT dialer for logical service "kai".
	var mu sync.Mutex
	var dialed []string
	RegisterZTDialer(func(ctx context.Context, service string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, service)
		mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, "tcp", srvAddr)
	})

	req2, _ := http.NewRequest(http.MethodPost, "http://kai.zt:8087/v1/decisions", strings.NewReader(`{}`))
	resp, err := client.Do(req2)
	if err != nil {
		t.Fatalf("http://kai.zt:8087 via EgressTransport: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("status=%d body=%q", resp.StatusCode, string(body))
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 1 || dialed[0] != "kai" {
		t.Fatalf("dialed services = %v, want [kai]", dialed)
	}
}
