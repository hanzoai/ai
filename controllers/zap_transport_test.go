// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controllers

import (
	"bufio"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
)

type testPQPKIFiles struct {
	caFile     string
	certFile   string
	keyFile    string
	serverTLS  *tls.Config
	clientPool *x509.CertPool
}

func writeTestMLDSA65PKI(t *testing.T) testPQPKIFiles {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-test-mldsa65-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(CA): %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("ParseCertificate(CA): %v", err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	caFile := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatalf("write ca.crt: %v", err)
	}

	signLeaf := func(serial int64, cn string, extUsage x509.ExtKeyUsage) (tls.Certificate, []byte, []byte) {
		leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa.GenerateKey(%s): %v", cn, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{extUsage},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, leafKey.Public(), caKey)
		if err != nil {
			t.Fatalf("CreateCertificate(%s): %v", cn, err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
		if err != nil {
			t.Fatalf("MarshalPKCS8PrivateKey(%s): %v", cn, err)
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatalf("ParseCertificate(%s): %v", cn, err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: leafKey, Leaf: leaf},
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	}

	serverCert, _, _ := signLeaf(2, "hanzo-enso-test", x509.ExtKeyUsageServerAuth)
	_, clientCertPEM, clientKeyPEM := signLeaf(3, "hanzo-cloud-test", x509.ExtKeyUsageClientAuth)

	certFile := filepath.Join(dir, "tls.crt")
	keyFile := filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certFile, clientCertPEM, 0o600); err != nil {
		t.Fatalf("write tls.crt: %v", err)
	}
	if err := os.WriteFile(keyFile, clientKeyPEM, 0o600); err != nil {
		t.Fatalf("write tls.key: %v", err)
	}

	serverTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})

	return testPQPKIFiles{
		caFile:     caFile,
		certFile:   certFile,
		keyFile:    keyFile,
		serverTLS:  serverTLS,
		clientPool: caPool,
	}
}

func startPurePQZAPHTTPServer(t *testing.T, tlsCfg *tls.Config, handler fasthttp.RequestHandler) (string, func()) {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ln := tls.NewListener(rawLn, tlsCfg)
	srv := &zaphttp.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	return rawLn.Addr().String(), func() {
		_ = srv.Close()
		_ = ln.Close()
	}
}

func TestZapTransport_PurePQ_BufferedAndSSE(t *testing.T) {
	pki := writeTestMLDSA65PKI(t)
	t.Setenv("HANZO_ZAP_TLS_CERT", pki.certFile)
	t.Setenv("HANZO_ZAP_TLS_KEY", pki.keyFile)
	t.Setenv("HANZO_ZAP_TLS_CA", pki.caFile)

	addr, stop := startPurePQZAPHTTPServer(t, pki.serverTLS, func(ctx *fasthttp.RequestCtx) {
		switch string(ctx.Path()) {
		case "/v1/models":
			ctx.Response.Header.Set("Content-Type", "application/json")
			ctx.Response.Header.Set("X-Transport", "pure-pq-zap")
			ctx.SetStatusCode(fasthttp.StatusOK)
			ctx.SetBodyString(`{"object":"list","data":[{"id":"enso-auto"}]}`)
		case "/v1/chat/completions":
			if got := string(ctx.Request.Header.Peek("Authorization")); got != "Bearer test-key" {
				ctx.SetStatusCode(fasthttp.StatusUnauthorized)
				return
			}
			ctx.Response.Header.Set("Content-Type", "text/event-stream")
			ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
				_, _ = w.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
				_ = w.Flush()
				_, _ = w.WriteString("data: [DONE]\n\n")
				_ = w.Flush()
			})
		default:
			ctx.SetStatusCode(fasthttp.StatusNotFound)
		}
	})
	defer stop()

	client := &http.Client{Transport: reaching(&http.Transport{})}

	// 1. Buffered GET /v1/models over zap://
	resp, err := client.Get("zap://" + addr + "/v1/models")
	if err != nil {
		t.Fatalf("GET zap:///v1/models: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Transport"); got != "pure-pq-zap" {
		t.Fatalf("X-Transport = %q, want pure-pq-zap", got)
	}
	if !strings.Contains(string(body), `"enso-auto"`) {
		t.Fatalf("body = %q, want enso-auto", string(body))
	}

	// 2. Streaming SSE POST /v1/chat/completions over zaps://
	req, err := http.NewRequest(http.MethodPost, "zaps://"+addr+"/v1/chat/completions", strings.NewReader(`{"model":"enso-auto","stream":true}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	sresp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST zaps:///v1/chat/completions: %v", err)
	}
	defer sresp.Body.Close()
	if sresp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d, want 200", sresp.StatusCode)
	}
	if ct := sresp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("stream content-type = %q, want text/event-stream", ct)
	}
	streamBytes, err := io.ReadAll(sresp.Body)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if !strings.Contains(string(streamBytes), `"hello"`) || !strings.Contains(string(streamBytes), `[DONE]`) {
		t.Fatalf("stream body = %q, missing chunks", string(streamBytes))
	}
}

func TestZapTransport_FailClosedWithoutPQCerts(t *testing.T) {
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")

	client := &http.Client{Transport: reaching(&http.Transport{})}
	_, err := client.Get("zap://127.0.0.1:1/v1/models")
	if err == nil {
		t.Fatal("expected fail-closed error when HANZO_ZAP_TLS_* is unset")
	}
	if !strings.Contains(err.Error(), "HANZO_ZAP_TLS_CERT") {
		t.Fatalf("err = %v, want explicit HANZO_ZAP_TLS_* error", err)
	}
}

func TestZapTransport_RejectsClassicalServerCert(t *testing.T) {
	pki := writeTestMLDSA65PKI(t)
	t.Setenv("HANZO_ZAP_TLS_CERT", pki.certFile)
	t.Setenv("HANZO_ZAP_TLS_KEY", pki.keyFile)
	t.Setenv("HANZO_ZAP_TLS_CA", pki.caFile)

	// Start a server with a classical Ed25519 cert (must be rejected by Pure-PQ client).
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(9),
		Subject:               pkix.Name{CommonName: "classical-server"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	classicalTLS := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
	}

	addr, stop := startPurePQZAPHTTPServer(t, classicalTLS, func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(fasthttp.StatusOK)
	})
	defer stop()

	client := &http.Client{Transport: reaching(&http.Transport{})}
	if _, err := client.Get("zap://" + addr + "/v1/models"); err == nil {
		t.Fatal("expected Pure-PQ client to reject classical Ed25519 server")
	}
}
