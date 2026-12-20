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
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
)

const (
	meshInternalSNI = "hanzo-pq-zap.internal"

	// zapStreamALPN negotiates multiplexed zap-proto.io/go v1.9.10 streaming
	// over Pure-PQ mTLS 1.3 (striped lanes + 256 KiB writeLoop coalescing) on
	// the same port as legacy zap-proto.io/http servers.
	zapStreamALPN = "zap-stream/1"

	zapStreamMethodHTTP    uint32 = 1
	defaultZAPMaxIdleConns        = 512
	defaultZAPTLSCacheTTL         = 5 * time.Second
)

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

type zapPeerMode int

const (
	zapPeerUnknown zapPeerMode = iota
	zapPeerMuxStream
	zapPeerLegacyHTTP
)

type zapPoolEntry struct {
	addr  string
	ztSvc string

	tr         *zaphttp.Transport
	epoch      atomic.Uint64
	prefetched chan net.Conn // 1-slot handoff of an already-handshaked legacy *tls.Conn

	dialMu  sync.Mutex
	dialing chan struct{} // single-flight gate: zero mutex held across network I/O
	mode    zapPeerMode
	mux     transport.Conn
}

type cachedPQTLS struct {
	certFile, keyFile, caFile, serverName string
	certMod, keyMod, caMod                time.Time
	certSize, keySize, caSize             int64
	checkedAt                             time.Time
	cfg                                   *tls.Config
}

var zapReqBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 4096)
		return &b
	},
}

// PurePQZAPTransport implements http.RoundTripper for zap://, zaps://,
// zap+pq://, zap+purepq://, zt://, zap+pq+zt://, zap+purepq+zt://, and
// zap+zt:// upstreams (e.g. zt://egress, zt://zen, zt://enso) over Pure-PQ
// mTLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA-65/87).
//
// When the peer negotiates ALPN "zap-stream/1" (zap-proto.io/go v1.9.10), all
// concurrent unary and SSE streaming requests multiplex over a persistent
// striped Pure-PQ mTLS 1.3 pool (DefaultLanes connections total, 256 KiB
// coalesced framing, zero per-request handshakes, transparent reconnect on
// peer drop). Legacy zap-proto.io/http peers transparently fall back to a
// persistent pooled zaphttp.Transport (maxIdleConns=512, cached TLS config).
//
// Fails closed if the configured client cert, key, or CA paths are missing or
// invalid — never falls back to plaintext or classical TLS curves.
type PurePQZAPTransport struct {
	mu           sync.RWMutex
	pools        map[string]*zapPoolEntry
	maxIdleConns int
	lanes        int
	certEnvs     []string
	keyEnvs      []string
	caEnvs       []string
	ztDial       ZTDialFunc

	tlsMu       sync.RWMutex
	tlsCache    map[string]*cachedPQTLS
	tlsCacheTTL time.Duration
	tlsLoads    atomic.Int64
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
		pools:        make(map[string]*zapPoolEntry),
		maxIdleConns: defaultZAPMaxIdleConns,
		lanes:        transport.DefaultLanes(),
		certEnvs:     append([]string(nil), certEnvs...),
		keyEnvs:      append([]string(nil), keyEnvs...),
		caEnvs:       append([]string(nil), caEnvs...),
		tlsCache:     make(map[string]*cachedPQTLS),
		tlsCacheTTL:  defaultZAPTLSCacheTTL,
	}
}

func (z *PurePQZAPTransport) resolveZTDialer() ZTDialFunc {
	if z.ztDial != nil {
		return z.ztDial
	}
	return registeredZTDialer()
}

func (z *PurePQZAPTransport) poolFor(addr, ztSvc string) *zapPoolEntry {
	key := addr
	if ztSvc != "" {
		key = "zt://" + ztSvc
	}
	z.mu.RLock()
	if entry, ok := z.pools[key]; ok {
		z.mu.RUnlock()
		return entry
	}
	z.mu.RUnlock()

	z.mu.Lock()
	defer z.mu.Unlock()
	if entry, ok := z.pools[key]; ok {
		return entry
	}
	tr := zaphttp.Dial("tcp", key)
	tr.SetReadTimeout(0)
	maxIdle := z.maxIdleConns
	if maxIdle <= 0 {
		maxIdle = defaultZAPMaxIdleConns
	}
	tr.SetMaxIdleConns(maxIdle)
	entry := &zapPoolEntry{addr: addr, ztSvc: ztSvc, tr: tr, prefetched: make(chan net.Conn, 1)}
	tr.SetDialContext(func(ctx context.Context, network, dialAddr string) (net.Conn, error) {
		select {
		case c := <-entry.prefetched:
			return c, nil
		default:
			return z.dialPurePQZAP(ctx, network, dialAddr, ztSvc, nil)
		}
	})
	z.pools[key] = entry
	return entry
}

func (z *PurePQZAPTransport) acquireMux(ctx context.Context, entry *zapPoolEntry) (transport.Conn, bool, error) {
	for {
		entry.dialMu.Lock()
		if entry.mode == zapPeerLegacyHTTP {
			entry.dialMu.Unlock()
			return nil, false, nil
		}
		if entry.mux != nil && !entry.mux.IsClosed() {
			c := entry.mux
			entry.dialMu.Unlock()
			return c, true, nil
		}
		if ch := entry.dialing; ch != nil {
			entry.dialMu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, false, context.Cause(ctx)
			}
		}
		ch := make(chan struct{})
		entry.dialing = ch
		entry.dialMu.Unlock()

		conn, mode, err := z.dialStripedMux(ctx, entry)

		entry.dialMu.Lock()
		if err == nil {
			entry.mode = mode
			entry.mux = conn
		}
		entry.dialing = nil
		close(ch)
		entry.dialMu.Unlock()

		if err != nil {
			return nil, false, err
		}
		return conn, mode == zapPeerMuxStream, nil
	}
}

func (z *PurePQZAPTransport) dialOneMuxLane(ctx context.Context, addr, ztSvc string, alpnCfg *tls.Config) (transport.Conn, error) {
	if ztSvc == "" {
		return transport.DialContextPurePQ(ctx, "tcp", addr, alpnCfg)
	}
	tc, err := z.dialPurePQZAP(ctx, "tcp", addr, ztSvc, []string{zapStreamALPN})
	if err != nil {
		return nil, err
	}
	return transport.NewStreamConn(tc, nil, nil), nil
}

func (z *PurePQZAPTransport) dialStripedMux(ctx context.Context, entry *zapPoolEntry) (transport.Conn, zapPeerMode, error) {
	addr, ztSvc := entry.addr, entry.ztSvc
	tlsCfg, err := z.loadClientTLS(addr, ztSvc)
	if err != nil {
		return nil, zapPeerUnknown, err
	}
	alpnCfg := tlsCfg.Clone()
	alpnCfg.NextProtos = []string{zapStreamALPN}

	// Probe lane 0 at the raw Pure-PQ *tls.Conn layer so a legacy zaphttp peer
	// reuses the already-handshaked connection with zero wasted dial.
	rawFirst, err := z.dialPurePQZAP(ctx, "tcp", addr, ztSvc, []string{zapStreamALPN})
	if err != nil {
		return nil, zapPeerUnknown, err
	}
	tc := rawFirst.(*tls.Conn)
	if tc.ConnectionState().NegotiatedProtocol != zapStreamALPN {
		select {
		case entry.prefetched <- tc:
		default:
			_ = tc.Close()
		}
		return nil, zapPeerLegacyHTTP, nil
	}
	first := transport.NewStreamConn(tc, nil, nil)

	lanes := z.lanes
	if lanes <= 0 {
		lanes = transport.DefaultLanes()
	}
	if lanes == 1 {
		return first, zapPeerMuxStream, nil
	}

	conns := make([]transport.Conn, lanes)
	conns[0] = first
	var wg sync.WaitGroup
	for i := 1; i < lanes; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			conns[idx], _ = z.dialOneMuxLane(ctx, addr, ztSvc, alpnCfg)
		}(i)
	}
	wg.Wait()

	live := make([]transport.Conn, 0, lanes)
	for _, c := range conns {
		if c != nil {
			live = append(live, c)
		}
	}
	return transport.NewStripedConn(live...), zapPeerMuxStream, nil
}

func (z *PurePQZAPTransport) evictMux(entry *zapPoolEntry, dead transport.Conn) {
	entry.dialMu.Lock()
	if entry.mux == dead {
		entry.mux = nil
		_ = dead.Close()
	}
	entry.dialMu.Unlock()
}

// CloseIdleConnections closes every idle Pure-PQ ZAP connection across all
// target pools. Active streaming responses are unaffected.
func (z *PurePQZAPTransport) CloseIdleConnections() {
	z.mu.RLock()
	entries := make([]*zapPoolEntry, 0, len(z.pools))
	for _, e := range z.pools {
		entries = append(entries, e)
	}
	z.mu.RUnlock()
	for _, e := range entries {
		e.tr.CloseIdleConnections()
		e.dialMu.Lock()
		if e.mux != nil {
			_ = e.mux.Close()
			e.mux = nil
		}
		e.dialMu.Unlock()
	}
}

// Close releases all pooled connections and clears cached TLS configs.
func (z *PurePQZAPTransport) Close() error {
	z.CloseIdleConnections()
	z.tlsMu.Lock()
	clear(z.tlsCache)
	z.tlsMu.Unlock()
	return nil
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

	entry := z.poolFor(addr, ztSvc)

	muxConn, ok, err := z.acquireMux(req.Context(), entry)
	if err != nil {
		return nil, err
	}
	if ok {
		return z.roundTripMux(req, entry, muxConn, freq)
	}
	return z.roundTripLegacy(req, entry, freq)
}

func (z *PurePQZAPTransport) roundTripMux(req *http.Request, entry *zapPoolEntry, conn transport.Conn, freq *fasthttp.Request) (*http.Response, error) {
	bp := zapReqBufPool.Get().(*[]byte)
	reqBytes, err := zaphttp.AppendRequest((*bp)[:0], freq)
	if err != nil {
		*bp = (*bp)[:0]
		zapReqBufPool.Put(bp)
		return nil, fmt.Errorf("zap transport: marshal request: %w", err)
	}
	defer func() {
		if cap(reqBytes) <= 1<<20 {
			*bp = reqBytes[:0]
			zapReqBufPool.Put(bp)
		}
	}()

	var stream transport.Stream
	var head []byte
	var stop func() bool

	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			var ok bool
			conn, ok, err = z.acquireMux(req.Context(), entry)
			if err != nil {
				return nil, err
			}
			if !ok {
				return z.roundTripLegacy(req, entry, freq)
			}
		}
		stream, err = conn.OpenStream(zapStreamMethodHTTP, reqBytes)
		if err != nil {
			if attempt == 0 && req.Context().Err() == nil && isStaleZAPConnErr(err) {
				z.evictMux(entry, conn)
				continue
			}
			return nil, err
		}
		stop = context.AfterFunc(req.Context(), func() { _ = stream.CloseSend() })
		head, err = stream.Recv()
		if err != nil {
			stop()
			_ = stream.CloseSend()
			if attempt == 0 && req.Context().Err() == nil && isStaleZAPConnErr(err) {
				z.evictMux(entry, conn)
				continue
			}
			if req.Context().Err() != nil {
				return nil, context.Cause(req.Context())
			}
			return nil, err
		}
		break
	}

	ft, err := zaphttp.FrameTypeOf(head)
	if err != nil {
		stop()
		_ = stream.CloseSend()
		return nil, fmt.Errorf("zap transport: response frame type: %w", err)
	}

	fresp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(fresp)

	if ft == zaphttp.FrameResponseHead {
		if err := zaphttp.UnmarshalResponseHead(head, fresp); err != nil {
			stop()
			_ = stream.CloseSend()
			return nil, fmt.Errorf("zap transport: unmarshal response head: %w", err)
		}
		hdr := make(http.Header)
		fresp.Header.VisitAll(func(k, v []byte) {
			hdr.Add(string(k), string(v))
		})
		status := fresp.StatusCode()
		return &http.Response{
			Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
			StatusCode:    status,
			Proto:         "ZAP/1.0",
			ProtoMajor:    1,
			ProtoMinor:    0,
			Header:        hdr,
			ContentLength: -1,
			Request:       req,
			Body: &zapMuxStreamBody{
				s:    stream,
				stop: stop,
			},
		}, nil
	}

	stop()
	_ = stream.CloseSend()
	if err := zaphttp.UnmarshalResponse(head, fresp); err != nil {
		return nil, fmt.Errorf("zap transport: unmarshal response: %w", err)
	}
	hdr := make(http.Header)
	fresp.Header.VisitAll(func(k, v []byte) {
		hdr.Add(string(k), string(v))
	})
	status := fresp.StatusCode()
	body := append([]byte(nil), fresp.Body()...)
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode:    status,
		Proto:         "ZAP/1.0",
		ProtoMajor:    1,
		ProtoMinor:    0,
		Header:        hdr,
		ContentLength: int64(len(body)),
		Request:       req,
		Body:          io.NopCloser(bytes.NewReader(body)),
	}, nil
}

func (z *PurePQZAPTransport) roundTripLegacy(req *http.Request, entry *zapPoolEntry, freq *fasthttp.Request) (*http.Response, error) {
	fresp := fasthttp.AcquireResponse()
	gen := entry.epoch.Load()
	err := entry.tr.DoContext(req.Context(), freq, fresp)
	if err != nil && req.Context().Err() == nil && isStaleZAPConnErr(err) {
		if entry.epoch.CompareAndSwap(gen, gen+1) {
			entry.tr.CloseIdleConnections()
		}
		fresp.Reset()
		err = entry.tr.DoContext(req.Context(), freq, fresp)
	}
	if err != nil {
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

type zapMuxStreamBody struct {
	s         transport.Stream
	stop      func() bool
	rest      []byte
	done      bool
	err       error
	closeOnce sync.Once
}

func (b *zapMuxStreamBody) Read(p []byte) (int, error) {
	if len(b.rest) > 0 {
		n := copy(p, b.rest)
		b.rest = b.rest[n:]
		return n, nil
	}
	if b.done {
		return 0, io.EOF
	}
	if b.err != nil {
		return 0, b.err
	}
	for {
		chunk, err := b.s.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				b.done = true
				return 0, io.EOF
			}
			b.err = err
			return 0, err
		}
		if len(chunk) == 0 {
			continue
		}
		n := copy(p, chunk)
		if n < len(chunk) {
			b.rest = chunk[n:]
		}
		return n, nil
	}
}

func (b *zapMuxStreamBody) Close() error {
	var err error
	b.closeOnce.Do(func() {
		if b.stop != nil {
			b.stop()
		}
		if b.s != nil {
			err = b.s.CloseSend()
		}
	})
	return err
}

func isStaleZAPConnErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, transport.ErrClosed) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "EOF") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "use of closed network connection")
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

	envServerName := firstEnv("EGRESS_TLS_SERVER_NAME", "HANZO_ZAP_TLS_SERVER_NAME")
	cacheKey := addr + "|" + ztSvc + "|" + envServerName

	now := time.Now()
	ttl := z.tlsCacheTTL
	if ttl <= 0 {
		ttl = defaultZAPTLSCacheTTL
	}

	z.tlsMu.RLock()
	cached := z.tlsCache[cacheKey]
	if cached != nil &&
		cached.certFile == certFile && cached.keyFile == keyFile && cached.caFile == caFile &&
		now.Sub(cached.checkedAt) < ttl {
		cfg := cached.cfg
		z.tlsMu.RUnlock()
		return cfg, nil
	}
	z.tlsMu.RUnlock()

	z.tlsMu.Lock()
	defer z.tlsMu.Unlock()
	cached = z.tlsCache[cacheKey]
	if cached != nil &&
		cached.certFile == certFile && cached.keyFile == keyFile && cached.caFile == caFile &&
		now.Sub(cached.checkedAt) < ttl {
		return cached.cfg, nil
	}

	certSt, err := os.Stat(certFile)
	if err != nil {
		return nil, fmt.Errorf("zap transport: stat client cert %q: %w", certFile, err)
	}
	keySt, err := os.Stat(keyFile)
	if err != nil {
		return nil, fmt.Errorf("zap transport: stat client key %q: %w", keyFile, err)
	}
	caSt, err := os.Stat(caFile)
	if err != nil {
		return nil, fmt.Errorf("zap transport: stat CA %q: %w", caFile, err)
	}

	if cached != nil &&
		cached.certFile == certFile && cached.keyFile == keyFile && cached.caFile == caFile &&
		cached.certMod.Equal(certSt.ModTime()) && cached.certSize == certSt.Size() &&
		cached.keyMod.Equal(keySt.ModTime()) && cached.keySize == keySt.Size() &&
		cached.caMod.Equal(caSt.ModTime()) && cached.caSize == caSt.Size() {
		cached.checkedAt = now
		return cached.cfg, nil
	}

	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("zap transport: load client keypair: %w", err)
	}
	if err := verifyStrictMLDSA65TLSCert(&cert, "zap transport client"); err != nil {
		return nil, err
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("zap transport: read CA %q: %w", caFile, err)
	}
	pool, err := parseStrictMLDSA65CAPool(caPEM)
	if err != nil {
		return nil, fmt.Errorf("zap transport: parse CA %q: %w", caFile, err)
	}

	serverName := envServerName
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
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyStrictPurePQTLSState(&cs)
		},
	}
	cfg := transport.PurePQTLSConfig(base)
	z.tlsLoads.Add(1)
	z.tlsCache[cacheKey] = &cachedPQTLS{
		certFile:   certFile,
		keyFile:    keyFile,
		caFile:     caFile,
		serverName: serverName,
		certMod:    certSt.ModTime(),
		keyMod:     keySt.ModTime(),
		caMod:      caSt.ModTime(),
		certSize:   certSt.Size(),
		keySize:    keySt.Size(),
		caSize:     caSt.Size(),
		checkedAt:  now,
		cfg:        cfg,
	}
	return cfg, nil
}

func resolveMeshServerName(ztSvc string, cert tls.Certificate) string {
	if len(cert.Certificate) > 0 {
		if leaf, err := x509.ParseCertificate(cert.Certificate[0]); err == nil && leaf.Subject.CommonName == meshInternalSNI {
			return meshInternalSNI
		}
	}
	return ztSvc
}

func (z *PurePQZAPTransport) dialPurePQZAP(ctx context.Context, network, addr, ztSvc string, nextProtos []string) (net.Conn, error) {
	tlsCfg, err := z.loadClientTLS(addr, ztSvc)
	if err != nil {
		return nil, err
	}
	if len(nextProtos) > 0 {
		tlsCfg = tlsCfg.Clone()
		tlsCfg.NextProtos = nextProtos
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
		nd := &net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		rawConn, err := nd.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if tcp, ok := rawConn.(*net.TCPConn); ok {
			_ = tcp.SetNoDelay(true)
			_ = tcp.SetKeepAlive(true)
			_ = tcp.SetKeepAlivePeriod(30 * time.Second)
		}
		tc = tls.Client(rawConn, tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, err
		}
	}
	cs := tc.ConnectionState()
	if err := verifyStrictPurePQTLSState(&cs); err != nil {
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
