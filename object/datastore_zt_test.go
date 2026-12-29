// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package object

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	datastore "github.com/hanzo-ds/go"
)

func TestDatastoreOptions_ZTDialerZeroDNS(t *testing.T) {
	// Non-ZT addresses keep stdlib DialContext == nil.
	nonZT := datastoreOptions("127.0.0.1:9000", "hanzo", "default", "")
	if nonZT.DialContext != nil {
		t.Fatal("expected nil DialContext for non-ZT address")
	}
	if nonZT.TLS != nil {
		t.Fatal("expected nil TLS for plaintext 127.0.0.1:9000")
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

func TestDatastoreOptions_NativePQTLS9440(t *testing.T) {
	dir := writeTestCertBundle(t, "cloud")
	t.Setenv("HANZO_DATASTORE_TLS_DIR", dir)

	// Explicit user + password must be preserved alongside mTLS certs (ClickHouse user+pass auth).
	opts := datastoreOptions("datastore:9440", "hanzo", "hanzo", "secret-pw")
	if opts.TLS == nil {
		t.Fatal("expected non-nil TLS config for datastore:9440")
	}
	if opts.TLS.MinVersion != tls.VersionTLS13 {
		t.Fatalf("MinVersion = 0x%04x, want TLS 1.3", opts.TLS.MinVersion)
	}
	if len(opts.TLS.CurvePreferences) == 0 || opts.TLS.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("CurvePreferences = %v, want MLKEM1024 first", opts.TLS.CurvePreferences)
	}
	if opts.TLS.ServerName != "datastore" {
		t.Fatalf("ServerName = %q, want datastore", opts.TLS.ServerName)
	}
	if opts.TLS.RootCAs == nil || len(opts.TLS.Certificates) != 1 {
		t.Fatal("expected loaded RootCAs and client certificate")
	}
	if opts.Auth.Username != "hanzo" || opts.Auth.Password != "secret-pw" {
		t.Fatalf("Auth mutated unexpectedly: user=%q pass=%q", opts.Auth.Username, opts.Auth.Password)
	}

	// Default user with empty password switches to cert CN for ssl_certificates auth.
	optsCN := datastoreOptions("datastore:9440", "hanzo", "default", "")
	if optsCN.Auth.Username != "cloud" || optsCN.Auth.Password != "" {
		t.Fatalf("Auth = (%q, %q), want (cloud, empty)", optsCN.Auth.Username, optsCN.Auth.Password)
	}

	// HTTP port 8443 sets HTTP protocol and TLS.
	optsHTTP := datastoreOptions("https://datastore:8443", "hanzo", "hanzo", "pw")
	if optsHTTP.Protocol != datastore.HTTP {
		t.Fatalf("Protocol = %v, want datastore.HTTP", optsHTTP.Protocol)
	}
	if len(optsHTTP.Addr) != 1 || optsHTTP.Addr[0] != "datastore:8443" {
		t.Fatalf("Addr = %v, want [datastore:8443]", optsHTTP.Addr)
	}
	if optsHTTP.TLS == nil {
		t.Fatal("expected non-nil TLS config for https://datastore:8443")
	}
}

func TestDatastoreOptions_ZT9440WrapsTLSHandshake(t *testing.T) {
	dir := writeTestCertBundle(t, "cloud")
	t.Setenv("HANZO_DATASTORE_TLS_DIR", dir)

	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)

	srvTLS := &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024, tls.X25519MLKEM768},
		Certificates:     []tls.Certificate{pair},
		ClientCAs:        pool,
		ClientAuth:       tls.RequireAndVerifyClientCert,
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	accepted := make(chan tls.CurveID, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		tc := c.(*tls.Conn)
		if err := tc.Handshake(); err == nil {
			accepted <- tc.ConnectionState().CurveID
		}
	}()

	RegisterDatastoreZTDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
	})
	t.Cleanup(func() { RegisterDatastoreZTDialer(nil) })

	opts := datastoreOptions("datastore.zt:9440", "hanzo", "cloud", "ignored-pw")
	if opts.Auth.Password != "" {
		t.Fatalf("expected password cleared when Username matches cert CN, got %q", opts.Auth.Password)
	}
	conn, err := opts.DialContext(context.Background(), opts.Addr[0])
	if err != nil {
		t.Fatalf("ZT PQ TLS dial failed: %v", err)
	}
	_ = conn.Close()
	select {
	case curve := <-accepted:
		if curve != tls.MLKEM1024 && curve != tls.X25519MLKEM768 {
			t.Fatalf("negotiated curve %v, want PQ KEM", curve)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server handshake")
	}
}

func writeTestCertBundle(t *testing.T, cn string) string {
	t.Helper()
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:              []string{"datastore", "datastore.zt"},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	for name, data := range map[string][]byte{
		"ca.crt":  certPEM,
		"tls.crt": certPEM,
		"tls.key": keyPEM,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
