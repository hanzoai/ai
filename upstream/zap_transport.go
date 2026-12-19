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
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
)

const meshInternalSNI = "hanzo-pq-zap.internal"

// ZTDialFunc dials a logical Hanzo Zero Trust (hanzozt) fabric service name
// (e.g. "egress", "zen", "enso") and returns the underlying zero-trust circuit.
type ZTDialFunc func(ctx context.Context, service string) (net.Conn, error)

var (
	ztDialMu      sync.RWMutex
	defaultZTDial ZTDialFunc
)

// RegisterZTDialer registers the process-wide Hanzo Zero Trust fabric dialer
// (hanzo.ai/cloud/sdk/zt.DialContext) so zt://, zap+pq+zt://, and *.zt
// upstreams share one IAM-authenticated hanzozt context with zero duplication.
func RegisterZTDialer(fn ZTDialFunc) {
	ztDialMu.Lock()
	defaultZTDial = fn
	ztDialMu.Unlock()
}

func registeredZTDialer() ZTDialFunc {
	ztDialMu.RLock()
	fn := defaultZTDial
	ztDialMu.RUnlock()
	return fn
}

// PurePQZAPTransport implements http.RoundTripper for zap://, zaps://,
// zap+pq://, zap+purepq://, zt://, zap+pq+zt://, zap+purepq+zt://, and
// zap+zt:// upstreams (e.g. zt://egress, zt://zen, zt://enso) over Pure-PQ
// mTLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA-65/87) carrying native zap-proto.io/http
// frames (including chunk-by-chunk SSE streaming).
//
// Fails closed if the configured client cert, key, or CA paths are missing or
// invalid — never falls back to plaintext or classical TLS curves.
type PurePQZAPTransport struct {
	mu       sync.Mutex
	pools    map[string]*zaphttp.Transport
	certEnvs []string
	keyEnvs  []string
	caEnvs   []string
	ztDial   ZTDialFunc
}

// NewPurePQZAPTransport returns a Pure-PQ mTLS 1.3 ZAP RoundTripper reading
// client credentials from EGRESS_TLS_{CERT,KEY,CA} with fallback to
// HANZO_ZAP_TLS_{CERT,KEY,CA} and HANZO_PQ_TLS_DIR.
func NewPurePQZAPTransport() *PurePQZAPTransport {
	return NewPurePQZAPTransportWithEnv(
		[]string{"EGRESS_TLS_CERT", "HANZO_ZAP_TLS_CERT"},
		[]string{"EGRESS_TLS_KEY", "HANZO_ZAP_TLS_KEY"},
		[]string{"EGRESS_TLS_CA", "HANZO_ZAP_TLS_CA"},
	)
}

// NewPurePQZAPTransportWithEnv returns a Pure-PQ mTLS 1.3 ZAP RoundTripper
// resolving cert, key, and CA paths from the given env var precedence lists.
func NewPurePQZAPTransportWithEnv(certEnvs, keyEnvs, caEnvs []string) *PurePQZAPTransport {
	return &PurePQZAPTransport{
		pools:    make(map[string]*zaphttp.Transport),
		certEnvs: append([]string(nil), certEnvs...),
		keyEnvs:  append([]string(nil), keyEnvs...),
		caEnvs:   append([]string(nil), caEnvs...),
	}
}

func (z *PurePQZAPTransport) resolveZTDialer() ZTDialFunc {
	if z.ztDial != nil {
		return z.ztDial
	}
	return registeredZTDialer()
}

func (z *PurePQZAPTransport) poolFor(addr, ztSvc string) *zaphttp.Transport {
	key := addr
	if ztSvc != "" {
		key = "zt://" + ztSvc
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	if tr, ok := z.pools[key]; ok {
		return tr
	}
	tr := zaphttp.Dial("tcp", key)
	// Let req.Context() govern deadlines and cancellation so long-lived SSE
	// inference streams are never cut short by a static read deadline.
	tr.SetReadTimeout(0)
	tr.SetDialContext(func(ctx context.Context, network, dialAddr string) (net.Conn, error) {
		return z.dialPurePQZAP(ctx, network, dialAddr, ztSvc)
	})
	z.pools[key] = tr
	return tr
}

func (z *PurePQZAPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("zap transport: nil request or URL")
	}
	addr := req.URL.Host
	if addr == "" {
		return nil, fmt.Errorf("zap transport: empty host in %q", req.URL.String())
	}
	ztSvc, _ := ztServiceName(req.URL.Scheme, addr)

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
	if err := z.poolFor(addr, ztSvc).DoContext(req.Context(), freq, fresp); err != nil {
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

func (z *PurePQZAPTransport) loadClientTLS(addr, ztSvc string) (*tls.Config, error) {
	certFile := firstEnv(z.certEnvs...)
	keyFile := firstEnv(z.keyEnvs...)
	caFile := firstEnv(z.caEnvs...)
	if dir := strings.TrimSpace(os.Getenv("HANZO_PQ_TLS_DIR")); dir != "" {
		if certFile == "" {
			certFile = filepath.Join(dir, "tls.crt")
		}
		if keyFile == "" {
			keyFile = filepath.Join(dir, "tls.key")
		}
		if caFile == "" {
			caFile = filepath.Join(dir, "ca.crt")
		}
	}
	if certFile == "" || keyFile == "" || caFile == "" {
		return nil, fmt.Errorf("zap transport: Pure-PQ mTLS requires %s, %s, and %s",
			strings.Join(z.certEnvs, "/"),
			strings.Join(z.keyEnvs, "/"),
			strings.Join(z.caEnvs, "/"))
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

	serverName := firstEnv("EGRESS_TLS_SERVER_NAME", "HANZO_ZAP_TLS_SERVER_NAME")
	if serverName == "" {
		if ztSvc != "" {
			serverName = resolveMeshServerName(ztSvc, cert)
		} else {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				host = addr
			}
			serverName = host
		}
	}
	base := &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		ServerName:   serverName,
	}
	return transport.PurePQTLSConfig(base), nil
}

func resolveMeshServerName(ztSvc string, cert tls.Certificate) string {
	if len(cert.Certificate) > 0 {
		if leaf, err := x509.ParseCertificate(cert.Certificate[0]); err == nil && leaf.Subject.CommonName == meshInternalSNI {
			return meshInternalSNI
		}
	}
	return ztSvc
}

func (z *PurePQZAPTransport) dialPurePQZAP(ctx context.Context, network, addr, ztSvc string) (net.Conn, error) {
	tlsCfg, err := z.loadClientTLS(addr, ztSvc)
	if err != nil {
		return nil, err
	}
	var tc *tls.Conn
	if ztSvc != "" {
		dialZT := z.resolveZTDialer()
		if dialZT == nil {
			return nil, fmt.Errorf("zap transport: zt://%s requires a registered hanzozt dialer", ztSvc)
		}
		rawConn, err := dialZT(ctx, ztSvc)
		if err != nil {
			return nil, fmt.Errorf("zap transport: zt dial %s: %w", ztSvc, err)
		}
		tc = tls.Client(rawConn, tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, err
		}
	} else {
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
		var ok bool
		tc, ok = conn.(*tls.Conn)
		if !ok {
			_ = conn.Close()
			return nil, fmt.Errorf("zap transport: expected *tls.Conn")
		}
	}
	cs := tc.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&cs); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("zap transport: pure-pq verification failed: %w", err)
	}
	return tc, nil
}

func ztServiceName(scheme, host string) (string, bool) {
	h := strings.TrimSpace(host)
	if h == "" {
		return "", false
	}
	if splitHost, _, err := net.SplitHostPort(h); err == nil {
		h = splitHost
	}
	h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
	if h == "" {
		return "", false
	}
	if strings.HasSuffix(h, ".zt") {
		name := strings.TrimSuffix(h, ".zt")
		if name == "" {
			return "", false
		}
		return name, true
	}
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "zt", "zap+pq+zt", "zap+purepq+zt", "zap+zt":
		return h, true
	default:
		return "", false
	}
}

func isZAPScheme(scheme string) bool {
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "zap", "zaps", "zap+pq", "zap+purepq", "zt", "zap+pq+zt", "zap+purepq+zt", "zap+zt":
		return true
	default:
		return false
	}
}
