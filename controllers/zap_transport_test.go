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
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hanzo.ai/ai/upstream"
	zaplib "lux.network/zap"
	"zap-proto.io/go/transport"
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
		Certificates:           []tls.Certificate{serverCert},
		ClientCAs:              caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		SessionTicketsDisabled: true,
		NextProtos:             nil,
	})

	return testPQPKIFiles{
		caFile:     caFile,
		certFile:   certFile,
		keyFile:    keyFile,
		serverTLS:  serverTLS,
		clientPool: caPool,
	}
}

type nativeZAPServerHandler func(req upstream.OpRequest, writeResp func(upstream.OpResponse) error, writeFrame func(upstream.StreamFrame) error) error

func startPurePQNativeZAPServer(t *testing.T, tlsCfg *tls.Config, handler nativeZAPServerHandler) (string, func()) {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ln := tls.NewListener(rawLn, tlsCfg)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				if tc, ok := conn.(*tls.Conn); ok {
					if err := tc.Handshake(); err != nil {
						return
					}
				}
				br := bufio.NewReader(conn)
				var rbuf, wbuf []byte
				writeResp := func(r upstream.OpResponse) error {
					var werr error
					wbuf, werr = upstream.WriteZapFrame(conn, wbuf, upstream.BuildOpResponseBytes(r))
					return werr
				}
				writeFrame := func(f upstream.StreamFrame) error {
					var werr error
					wbuf, werr = upstream.WriteZapFrame(conn, wbuf, upstream.BuildStreamFrameBytes(f))
					return werr
				}
				for {
					rbuf, err = upstream.ReadZapFrameInto(br, rbuf, upstream.DefaultMaxZAPFrameSize)
					if err != nil {
						return
					}
					msg, err := zaplib.Parse(rbuf)
					if err != nil {
						return
					}
					opReq, err := upstream.ReadOpRequest(msg)
					if err != nil {
						return
					}
					if err := handler(opReq, writeResp, writeFrame); err != nil {
						return
					}
				}
			}(c)
		}
	}()
	return rawLn.Addr().String(), func() {
		_ = ln.Close()
	}
}

func headerLookup(hdrs []upstream.HeaderPair, name string) string {
	for _, kv := range hdrs {
		if strings.EqualFold(kv.Key, name) {
			return kv.Value
		}
	}
	return ""
}

func TestZapTransport_PurePQ_UnaryAndStreaming(t *testing.T) {
	pki := writeTestMLDSA65PKI(t)
	t.Setenv("HANZO_ZAP_TLS_CERT", pki.certFile)
	t.Setenv("HANZO_ZAP_TLS_KEY", pki.keyFile)
	t.Setenv("HANZO_ZAP_TLS_CA", pki.caFile)

	addr, stop := startPurePQNativeZAPServer(t, pki.serverTLS, func(req upstream.OpRequest, writeResp func(upstream.OpResponse) error, writeFrame func(upstream.StreamFrame) error) error {
		switch req.OpID {
		case "GET /v1/models":
			return writeResp(upstream.OpResponse{
				Status: http.StatusOK,
				Headers: []upstream.HeaderPair{
					{Key: "Content-Type", Value: "application/json"},
					{Key: "X-Transport", Value: "pure-pq-zap-native"},
				},
				Payload: []byte(`{"object":"list","data":[{"id":"enso-auto"}]}`),
			})
		case "POST /v1/chat/completions":
			if got := headerLookup(req.Headers, "Authorization"); got != "Bearer test-key" {
				return writeResp(upstream.OpResponse{Status: http.StatusUnauthorized})
			}
			if err := writeResp(upstream.OpResponse{
				Status:    http.StatusOK,
				EdgeFlags: upstream.EdgeFlagStreaming,
				Headers:   []upstream.HeaderPair{{Key: "Content-Type", Value: "application/octet-stream"}},
			}); err != nil {
				return err
			}
			if err := writeFrame(upstream.StreamFrame{
				StreamID: req.StreamID,
				Seq:      1,
				Flags:    upstream.StreamFlagData,
				Data:     []byte(`{"choices":[{"delta":{"content":"hello"}}]}`),
			}); err != nil {
				return err
			}
			return writeFrame(upstream.StreamFrame{
				StreamID: req.StreamID,
				Seq:      2,
				Flags:    upstream.StreamFlagData | upstream.StreamFlagEnd,
				Data:     []byte(`{"done":true}`),
			})
		default:
			return writeResp(upstream.OpResponse{Status: http.StatusNotFound})
		}
	})
	defer stop()

	client := &http.Client{Transport: reaching(&http.Transport{})}

	// 1. Unary GET /v1/models over zap+native+pq:// and zap://
	for _, scheme := range []string{"zap+native+pq", "zap"} {
		resp, err := client.Get(scheme + "://" + addr + "/v1/models")
		if err != nil {
			t.Fatalf("GET %s:///v1/models: %v", scheme, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", scheme, resp.StatusCode)
		}
		if got := resp.Header.Get("X-Transport"); got != "pure-pq-zap-native" {
			t.Fatalf("%s X-Transport = %q, want pure-pq-zap-native", scheme, got)
		}
		if !strings.Contains(string(body), `"enso-auto"`) {
			t.Fatalf("%s body = %q, want enso-auto", scheme, string(body))
		}
	}

	// 2. Incremental binary streaming POST /v1/chat/completions over zaps://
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
	defer func() { _ = sresp.Body.Close() }()
	if sresp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d, want 200", sresp.StatusCode)
	}
	streamBytes, err := io.ReadAll(sresp.Body)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if !strings.Contains(string(streamBytes), `"hello"`) || !strings.Contains(string(streamBytes), `"done":true`) {
		t.Fatalf("stream body = %q, missing binary chunks", string(streamBytes))
	}
}

func TestZapTransport_RejectsLegacyZapHTTPSchemes(t *testing.T) {
	client := &http.Client{Transport: reaching(&http.Transport{})}
	for _, scheme := range []string{"zap-http", "zap+http", "zaphttp"} {
		_, err := client.Get(scheme + "://127.0.0.1:9653/v1/models")
		if !errors.Is(err, upstream.ErrZapHTTPForbidden) {
			t.Fatalf("%s:// err = %v, want upstream.ErrZapHTTPForbidden", scheme, err)
		}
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

func TestZapTransport_RejectsClassicalAndP256ServerCerts(t *testing.T) {
	pki := writeTestMLDSA65PKI(t)
	t.Setenv("HANZO_ZAP_TLS_CERT", pki.certFile)
	t.Setenv("HANZO_ZAP_TLS_KEY", pki.keyFile)
	t.Setenv("HANZO_ZAP_TLS_CA", pki.caFile)

	// 1. Classical Ed25519 cert must be rejected fail-closed.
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
		t.Fatalf("CreateCertificate(Ed25519): %v", err)
	}
	classicalTLS := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
	}
	addr, stop := startPurePQNativeZAPServer(t, classicalTLS, func(_ upstream.OpRequest, writeResp func(upstream.OpResponse) error, _ func(upstream.StreamFrame) error) error {
		return writeResp(upstream.OpResponse{Status: http.StatusOK})
	})
	defer stop()

	client := &http.Client{Transport: reaching(&http.Transport{})}
	if _, err := client.Get("zap://" + addr + "/v1/models"); err == nil {
		t.Fatal("expected Pure-PQ client to reject classical Ed25519 server")
	}

	// 2. Classical NIST P-256 cert/curve must be rejected unconditionally.
	p256Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa P-256: %v", err)
	}
	p256DER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &p256Key.PublicKey, p256Key)
	if err != nil {
		t.Fatalf("CreateCertificate(P-256): %v", err)
	}
	p256TLS := &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.CurveP256},
		Certificates:     []tls.Certificate{{Certificate: [][]byte{p256DER}, PrivateKey: p256Key}},
	}
	p256Addr, stopP256 := startPurePQNativeZAPServer(t, p256TLS, func(_ upstream.OpRequest, writeResp func(upstream.OpResponse) error, _ func(upstream.StreamFrame) error) error {
		return writeResp(upstream.OpResponse{Status: http.StatusOK})
	})
	defer stopP256()

	if _, err := client.Get("zap+native+pq://" + p256Addr + "/v1/models"); err == nil {
		t.Fatal("expected Pure-PQ client to reject NIST P-256 server")
	}
}
