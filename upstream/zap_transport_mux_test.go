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

package upstream

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	zaplib "lux.network/zap"
	"zap-proto.io/go/transport"
)

type countingAcceptLn struct {
	net.Listener
	accepts atomic.Int64
	mu      sync.Mutex
	conns   []net.Conn
}

func (l *countingAcceptLn) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.accepts.Add(1)
		l.mu.Lock()
		l.conns = append(l.conns, c)
		l.mu.Unlock()
	}
	return c, err
}

func (l *countingAcceptLn) dropAll() {
	l.mu.Lock()
	conns := l.conns
	l.conns = nil
	l.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// serveNativePQZAPConn runs a full per-connection loop where the handler controls
// both the 0x83 OpResponse and any subsequent 0x84 StreamFrame writes directly.
func serveNativePQZAPConn(ln net.Listener, handle func(req OpRequest, writeResp func(OpResponse) error, writeFrame func(StreamFrame) error) error) {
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
				writeResp := func(r OpResponse) error {
					var werr error
					wbuf, werr = WriteZapFrame(conn, wbuf, BuildOpResponseBytes(r))
					return werr
				}
				writeFrame := func(f StreamFrame) error {
					var werr error
					wbuf, werr = WriteZapFrame(conn, wbuf, BuildStreamFrameBytes(f))
					return werr
				}
				for {
					rbuf, err = ReadZapFrameInto(br, rbuf, DefaultMaxZAPFrameSize)
					if err != nil {
						return
					}
					msg, err := zaplib.Parse(rbuf)
					if err != nil {
						return
					}
					opReq, err := ReadOpRequest(msg)
					if err != nil {
						return
					}
					if err := handle(opReq, writeResp, writeFrame); err != nil {
						return
					}
				}
			}(c)
		}
	}()
}

func TestPurePQZAPWireCodecsRoundTrip(t *testing.T) {
	origReq := OpRequest{
		OpID:        "POST /v1/chat/completions?stream=true",
		TenantID:    "acme",
		UserID:      "alice",
		IsAdmin:     true,
		Permissions: 42,
		EdgeFlags:   EdgeFlagStreaming | EdgeFlagBillingDecided,
		StreamID:    "s-7",
		Headers: []HeaderPair{
			{Key: "Authorization", Value: "Bearer tok"},
			{Key: "Content-Type", Value: "application/json"},
		},
		Payload: []byte(`{"model":"zen6","stream":true}`),
	}
	rawReq := BuildOpRequestBytes(origReq)
	msgReq, err := zaplib.Parse(rawReq)
	if err != nil {
		t.Fatalf("Parse(OpRequest): %v", err)
	}
	gotReq, err := ReadOpRequest(msgReq)
	if err != nil {
		t.Fatalf("ReadOpRequest: %v", err)
	}
	if gotReq.OpID != origReq.OpID || gotReq.TenantID != origReq.TenantID || gotReq.UserID != origReq.UserID ||
		!gotReq.IsAdmin || gotReq.Permissions != 42 || gotReq.EdgeFlags != origReq.EdgeFlags ||
		gotReq.StreamID != origReq.StreamID || len(gotReq.Headers) != 2 || !bytes.Equal(gotReq.Payload, origReq.Payload) {
		t.Fatalf("OpRequest round-trip mismatch: got %+v, want %+v", gotReq, origReq)
	}

	origResp := OpResponse{
		Status:    http.StatusAccepted,
		EdgeFlags: EdgeFlagStreaming,
		Headers:   []HeaderPair{{Key: "Content-Type", Value: "application/octet-stream"}},
		Payload:   []byte("head-bytes"),
	}
	msgResp, err := zaplib.Parse(BuildOpResponseBytes(origResp))
	if err != nil {
		t.Fatalf("Parse(OpResponse): %v", err)
	}
	gotResp, err := ReadOpResponse(msgResp)
	if err != nil {
		t.Fatalf("ReadOpResponse: %v", err)
	}
	if gotResp.Status != origResp.Status || gotResp.EdgeFlags != origResp.EdgeFlags ||
		len(gotResp.Headers) != 1 || !bytes.Equal(gotResp.Payload, origResp.Payload) {
		t.Fatalf("OpResponse round-trip mismatch: got %+v, want %+v", gotResp, origResp)
	}

	origFrame := StreamFrame{
		StreamID: "s-7",
		Seq:      9,
		Flags:    StreamFlagData | StreamFlagEnd,
		Data:     []byte{0x01, 0x02, 0xfe, 0xff},
	}
	msgFrame, err := zaplib.Parse(BuildStreamFrameBytes(origFrame))
	if err != nil {
		t.Fatalf("Parse(StreamFrame): %v", err)
	}
	gotFrame, err := ReadStreamFrame(msgFrame)
	if err != nil {
		t.Fatalf("ReadStreamFrame: %v", err)
	}
	if gotFrame.StreamID != origFrame.StreamID || gotFrame.Seq != origFrame.Seq ||
		gotFrame.Flags != origFrame.Flags || !bytes.Equal(gotFrame.Data, origFrame.Data) {
		t.Fatalf("StreamFrame round-trip mismatch: got %+v, want %+v", gotFrame, origFrame)
	}
}

func TestPurePQZAPTransportNativeUnaryAndStreamingReuseAndReconnect(t *testing.T) {
	pki := makeTestEgressMLDSA65PKI(t)
	srvTLS := pki.serverTLS.Clone()
	srvTLS.NextProtos = nil
	srvTLS.SessionTicketsDisabled = true

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cln := &countingAcceptLn{Listener: transport.WrapPurePQListener(rawLn, srvTLS)}
	defer func() { _ = cln.Close() }()

	gateChunk2 := make(chan struct{})
	var sawGate atomic.Bool

	serveNativePQZAPConn(cln, func(req OpRequest, writeResp func(OpResponse) error, writeFrame func(StreamFrame) error) error {
		if strings.Contains(req.OpID, "/v1/incremental") {
			if err := writeResp(OpResponse{
				Status:    http.StatusOK,
				EdgeFlags: EdgeFlagStreaming,
				Headers:   []HeaderPair{{Key: "Content-Type", Value: "application/octet-stream"}},
			}); err != nil {
				return err
			}
			if err := writeFrame(StreamFrame{
				StreamID: req.StreamID,
				Seq:      1,
				Flags:    StreamFlagData,
				Data:     []byte("chunk-1:"),
			}); err != nil {
				return err
			}
			<-gateChunk2
			sawGate.Store(true)
			return writeFrame(StreamFrame{
				StreamID: req.StreamID,
				Seq:      2,
				Flags:    StreamFlagData | StreamFlagEnd,
				Data:     []byte("chunk-2"),
			})
		}

		if bytes.Contains(req.Payload, []byte(`"stream":true`)) {
			if err := writeResp(OpResponse{
				Status:    http.StatusOK,
				EdgeFlags: EdgeFlagStreaming,
				Headers:   []HeaderPair{{Key: "Content-Type", Value: "application/octet-stream"}},
			}); err != nil {
				return err
			}
			for i := 0; i < 8; i++ {
				if err := writeFrame(StreamFrame{
					StreamID: req.StreamID,
					Seq:      uint64(i + 1),
					Flags:    StreamFlagData,
					Data:     []byte(fmt.Sprintf("tok%d|", i)),
				}); err != nil {
					return err
				}
			}
			return writeFrame(StreamFrame{
				StreamID: req.StreamID,
				Seq:      9,
				Flags:    StreamFlagEnd,
			})
		}

		return writeResp(OpResponse{
			Status:  http.StatusOK,
			Headers: []HeaderPair{{Key: "Content-Type", Value: "application/json"}},
			Payload: []byte(`{"native_pq_zap":true}`),
		})
	})

	t.Setenv("EGRESS_TLS_CERT", "")
	t.Setenv("EGRESS_TLS_KEY", "")
	t.Setenv("EGRESS_TLS_CA", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", pki.certFile)
	t.Setenv("HANZO_ZAP_TLS_KEY", pki.keyFile)
	t.Setenv("HANZO_ZAP_TLS_CA", pki.caFile)

	tr := NewPurePQZAPTransport()
	defer func() { _ = tr.Close() }()
	hc := &http.Client{Transport: tr}
	baseURL := "zap+native+pq://" + rawLn.Addr().String()

	// 1. Incremental streaming proof: chunk-1 must arrive BEFORE chunk-2 is released
	// (proves zero buffering-until-EOF and zero UTF-8 SSE framing).
	incReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/v1/incremental", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	incResp, err := hc.Do(incReq)
	if err != nil {
		t.Fatalf("incremental stream request failed: %v", err)
	}
	firstBuf := make([]byte, 8)
	if _, err := io.ReadFull(incResp.Body, firstBuf); err != nil {
		t.Fatalf("read first incremental chunk: %v", err)
	}
	if string(firstBuf) != "chunk-1:" {
		t.Fatalf("first chunk = %q, want %q", string(firstBuf), "chunk-1:")
	}
	if sawGate.Load() {
		t.Fatal("server already passed chunk-2 gate before client read chunk-1")
	}
	close(gateChunk2)
	rest, err := io.ReadAll(incResp.Body)
	_ = incResp.Body.Close()
	if err != nil {
		t.Fatalf("read remainder: %v", err)
	}
	if string(rest) != "chunk-2" {
		t.Fatalf("second chunk = %q, want %q", string(rest), "chunk-2")
	}

	// 2. Concurrent waves reuse pooled Pure-PQ connections and cached TLS config.
	const concurrency = 16
	for wave := 1; wave <= 2; wave++ {
		var wg sync.WaitGroup
		errCh := make(chan error, concurrency)
		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/v1/relay", strings.NewReader(`{"stream":true}`))
				if err != nil {
					errCh <- err
					return
				}
				resp, err := hc.Do(req)
				if err != nil {
					errCh <- err
					return
				}
				body, rerr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if rerr != nil {
					errCh <- rerr
					return
				}
				if resp.StatusCode != http.StatusOK || bytes.Count(body, []byte("tok")) != 8 {
					errCh <- fmt.Errorf("bad stream: status=%d body=%q", resp.StatusCode, string(body))
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("wave %d error: %v", wave, err)
		}
	}

	if accepts := cln.accepts.Load(); accepts < 1 || accepts > concurrency {
		t.Fatalf("2 waves of %d concurrent requests used %d Pure-PQ handshakes, want in [1, %d]", concurrency, accepts, concurrency)
	}
	if loads := tr.tlsLoads.Load(); loads != 1 {
		t.Fatalf("TLS config loaded %d times, want 1", loads)
	}

	// 3. Server drops all idle connections -> client transparently reconnects.
	beforeDrop := cln.accepts.Load()
	cln.dropAll()
	time.Sleep(25 * time.Millisecond)

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/v1/relay", strings.NewReader(`{"stream":false}`))
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("unary post after server drop failed: %v", err)
	}
	got, rerr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if rerr != nil || resp.StatusCode != http.StatusOK || string(got) != `{"native_pq_zap":true}` {
		t.Fatalf("unexpected response after reconnect: status=%d body=%q err=%v", resp.StatusCode, string(got), rerr)
	}
	if after := cln.accepts.Load(); after <= beforeDrop {
		t.Fatalf("expected reconnect handshakes > %d, got %d", beforeDrop, after)
	}
}

func TestPurePQZAPTransportRejectsLegacyZapHTTP(t *testing.T) {
	tr := NewPurePQZAPTransport()
	defer func() { _ = tr.Close() }()

	base := &http.Transport{}
	RegisterZAPProtocols(base, tr)
	clients := []*http.Client{
		{Transport: tr},
		{Transport: EgressTransport(nil)},
		{Transport: base},
	}

	for _, scheme := range []string{"zap-http", "zap+http", "zaphttp", "zap-http+pq", "zap+http+pq", "zaphttp+pq"} {
		if !IsZapHTTPScheme(scheme) {
			t.Errorf("IsZapHTTPScheme(%q) = false, want true", scheme)
		}
		if IsZAPScheme(scheme) {
			t.Errorf("IsZAPScheme(%q) = true, want false", scheme)
		}
		if _, _, err := parseEgressURLs(scheme + "://egress.internal:9653"); !errors.Is(err, ErrZapHTTPForbidden) {
			t.Errorf("parseEgressURLs(%s://...) = %v, want ErrZapHTTPForbidden", scheme, err)
		}
		for idx, hc := range clients {
			req, err := http.NewRequest(http.MethodGet, scheme+"://127.0.0.1:9653/v1/models", nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = hc.Do(req)
			if !errors.Is(err, ErrZapHTTPForbidden) {
				t.Errorf("client[%d] %s:// err = %v, want ErrZapHTTPForbidden", idx, scheme, err)
			}
		}
	}
}

func TestPurePQZAPTransportBansP256Unconditionally(t *testing.T) {
	p256Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(77),
		Subject:               pkix.Name{CommonName: "p256-banned"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &p256Key.PublicKey, p256Key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	if err := checkZAPTLSStateNoP256(&tls.ConnectionState{CurveID: tls.CurveP256}); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("CurveP256 err = %v, want ErrP256Banned", err)
	}
	if err := checkZAPTLSStateNoP256(&tls.ConnectionState{CurveID: tls.SecP256r1MLKEM768}); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("SecP256r1MLKEM768 err = %v, want ErrP256Banned", err)
	}
	if err := checkZAPTLSStateNoP256(&tls.ConnectionState{CurveID: tls.MLKEM1024, PeerCertificates: []*x509.Certificate{cert}}); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("P-256 peer cert err = %v, want ErrP256Banned", err)
	}
	if err := verifyStrictMLDSA65TLSCert(&tls.Certificate{Certificate: [][]byte{der}, PrivateKey: p256Key}, "test"); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("verifyStrictMLDSA65TLSCert(P-256) err = %v, want ErrP256Banned", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if _, err := parseStrictMLDSA65CAPool(pemBytes); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("parseStrictMLDSA65CAPool(P-256) err = %v, want ErrP256Banned", err)
	}

	// End-to-end dial against a P-256 TLS 1.3 server must fail closed.
	pki := makeTestEgressMLDSA65PKI(t)
	t.Setenv("EGRESS_TLS_CERT", "")
	t.Setenv("EGRESS_TLS_KEY", "")
	t.Setenv("EGRESS_TLS_CA", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", pki.certFile)
	t.Setenv("HANZO_ZAP_TLS_KEY", pki.keyFile)
	t.Setenv("HANZO_ZAP_TLS_CA", pki.caFile)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p256Ln := tls.NewListener(rawLn, &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.CurveP256},
		Certificates:     []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: p256Key}},
	})
	defer func() { _ = p256Ln.Close() }()
	serveNativePQZAPConn(p256Ln, func(req OpRequest, writeResp func(OpResponse) error, _ func(StreamFrame) error) error {
		return writeResp(OpResponse{Status: http.StatusOK})
	})

	tr := NewPurePQZAPTransport()
	defer func() { _ = tr.Close() }()
	hc := &http.Client{Transport: tr}
	req, _ := http.NewRequest(http.MethodGet, "zap+native+pq://"+rawLn.Addr().String()+"/v1/models", nil)
	if _, err := hc.Do(req); err == nil {
		t.Fatal("PurePQZAPTransport unexpectedly accepted a NIST P-256 server")
	}
}
