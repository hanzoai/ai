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
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
)

// zapTransport implements http.RoundTripper for zap:// and zaps:// upstreams
// (e.g. hanzo-enso:4100, hanzo-zen:4101) over Pure-PQ mTLS 1.3 (MLKEM1024 +
// FIPS 204 ML-DSA-65/87) carrying native zap-proto.io/http frames (including
// chunk-by-chunk SSE streaming).
//
// Fails closed if HANZO_ZAP_TLS_CERT / HANZO_ZAP_TLS_KEY / HANZO_ZAP_TLS_CA are
// missing or invalid — never falls back to plaintext or classical TLS curves.
type zapTransport struct {
	mu    sync.Mutex
	pools map[string]*zaphttp.Transport
}

func newZapTransport() *zapTransport {
	return &zapTransport{
		pools: make(map[string]*zaphttp.Transport),
	}
}

func (z *zapTransport) poolFor(addr string) *zaphttp.Transport {
	z.mu.Lock()
	defer z.mu.Unlock()
	if tr, ok := z.pools[addr]; ok {
		return tr
	}
	tr := zaphttp.Dial("tcp", addr)
	// Let req.Context() govern deadlines and cancellation so long-lived SSE
	// inference streams are never cut short by a static read deadline.
	tr.SetReadTimeout(0)
	tr.SetDialContext(dialPurePQZAP)
	z.pools[addr] = tr
	return tr
}

func (z *zapTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("zap transport: nil request or URL")
	}
	addr := req.URL.Host
	if addr == "" {
		return nil, fmt.Errorf("zap transport: empty host in %q", req.URL.String())
	}

	freq := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(freq)

	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	freq.Header.SetMethod(method)
	freq.SetRequestURI(req.URL.RequestURI())
	host := req.Host
	if host == "" {
		host = addr
	}
	freq.Header.SetHost(host)

	for k, vals := range req.Header {
		for i, v := range vals {
			if i == 0 {
				freq.Header.Set(k, v)
			} else {
				freq.Header.Add(k, v)
			}
		}
	}

	if req.Body != nil {
		body, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("zap transport: read request body: %w", err)
		}
		freq.SetBodyRaw(body)
	}

	fresp := fasthttp.AcquireResponse()
	if err := z.poolFor(addr).DoContext(req.Context(), freq, fresp); err != nil {
		fasthttp.ReleaseResponse(fresp)
		return nil, err
	}

	hdr := make(http.Header)
	fresp.Header.VisitAll(func(k, v []byte) {
		hdr.Add(string(k), string(v))
	})

	status := fresp.StatusCode()
	resp := &http.Response{
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode:    status,
		Proto:         "ZAP/1.0",
		ProtoMajor:    1,
		ProtoMinor:    0,
		Header:        hdr,
		ContentLength: -1,
		Request:       req,
	}

	if fresp.IsBodyStream() {
		resp.Body = &zapStreamBody{
			rc:   fresp.BodyStream(),
			resp: fresp,
		}
		return resp, nil
	}

	body := append([]byte(nil), fresp.Body()...)
	fasthttp.ReleaseResponse(fresp)
	resp.ContentLength = int64(len(body))
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

type zapStreamBody struct {
	rc     io.Reader
	resp   *fasthttp.Response
	closed bool
}

func (b *zapStreamBody) Read(p []byte) (int, error) {
	if b.rc == nil {
		return 0, io.EOF
	}
	return b.rc.Read(p)
}

func (b *zapStreamBody) Close() error {
	if b.closed {
		return nil
	}
	b.closed = true
	var err error
	if c, ok := b.rc.(io.Closer); ok {
		err = c.Close()
	}
	fasthttp.ReleaseResponse(b.resp)
	b.resp = nil
	b.rc = nil
	return err
}

// loadPurePQZAPClientTLS builds a fail-closed Pure-PQ mTLS 1.3 client config
// (MLKEM1024 + ML-DSA-65/87) from HANZO_ZAP_TLS_CERT, HANZO_ZAP_TLS_KEY, and
// HANZO_ZAP_TLS_CA.
func loadPurePQZAPClientTLS(addr string) (*tls.Config, error) {
	certFile := strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_CERT"))
	keyFile := strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_KEY"))
	caFile := strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_CA"))
	if certFile == "" || keyFile == "" || caFile == "" {
		return nil, fmt.Errorf("zap transport: Pure-PQ mTLS requires HANZO_ZAP_TLS_CERT, HANZO_ZAP_TLS_KEY, and HANZO_ZAP_TLS_CA")
	}

	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("zap transport: load client keypair: %w", err)
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("zap transport: read CA %q: %w", caFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("zap transport: parse CA %q: no certificates found", caFile)
	}

	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	base := &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		ServerName:   host,
	}
	return transport.PurePQTLSConfig(base), nil
}

func dialPurePQZAP(ctx context.Context, network, addr string) (net.Conn, error) {
	tlsCfg, err := loadPurePQZAPClientTLS(addr)
	if err != nil {
		return nil, err
	}
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		},
		Config: tlsCfg,
	}
	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	tc, ok := conn.(*tls.Conn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("zap transport: expected *tls.Conn")
	}
	cs := tc.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&cs); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("zap transport: pure-pq verification failed: %w", err)
	}
	return tc, nil
}
