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
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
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

func TestPurePQZAPTransportStripedMuxReuseAndReconnect(t *testing.T) {
	pki := makeTestEgressMLDSA65PKI(t)
	muxTLS := pki.serverTLS.Clone()
	muxTLS.NextProtos = []string{zapStreamALPN, "zap-http/1"}

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cln := &countingAcceptLn{Listener: transport.WrapPurePQListener(rawLn, muxTLS)}
	muxSrv := transport.ServeStream(cln, nil, func(_ uint32, init []byte, s transport.Stream) {
		var req fasthttp.Request
		if err := zaphttp.UnmarshalRequest(init, &req); err != nil {
			return
		}
		var resp fasthttp.Response
		resp.SetStatusCode(fasthttp.StatusOK)
		if bytes.Contains(req.Body(), []byte(`"stream":true`)) {
			resp.Header.SetContentType("text/event-stream")
			head, err := zaphttp.MarshalResponseHead(&resp)
			if err != nil {
				return
			}
			if err := s.Send(head); err != nil {
				return
			}
			for i := 0; i < 16; i++ {
				chunk := fmt.Sprintf("data: {\"id\":\"%d\",\"choices\":[{\"delta\":{\"content\":\" tok%d\"}}]}\n\n", i, i)
				if err := s.Send([]byte(chunk)); err != nil {
					return
				}
			}
			_ = s.Send([]byte("data: [DONE]\n\n"))
			return
		}
		resp.Header.SetContentType("application/json")
		resp.SetBodyString(`{"mux_ok":true}`)
		if frame, err := zaphttp.MarshalResponse(&resp); err == nil {
			_ = s.Send(frame)
		}
	})
	defer func() {
		_ = muxSrv.Close()
		_ = cln.Close()
	}()

	t.Setenv("EGRESS_TLS_CERT", "")
	t.Setenv("EGRESS_TLS_KEY", "")
	t.Setenv("EGRESS_TLS_CA", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", pki.certFile)
	t.Setenv("HANZO_ZAP_TLS_KEY", pki.keyFile)
	t.Setenv("HANZO_ZAP_TLS_CA", pki.caFile)

	tr := NewPurePQZAPTransport()
	defer func() { _ = tr.Close() }()
	hc := &http.Client{Transport: tr}
	urlStr := "zap+pq://" + rawLn.Addr().String() + "/v1/relay"

	const concurrency = 100
	for wave := 1; wave <= 2; wave++ {
		var wg sync.WaitGroup
		errCh := make(chan error, concurrency)
		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, urlStr, strings.NewReader(`{"stream":true}`))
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
				if resp.StatusCode != http.StatusOK || bytes.Count(body, []byte(" tok")) != 16 || !bytes.Contains(body, []byte("[DONE]")) {
					errCh <- fmt.Errorf("bad stream: status=%d toks=%d", resp.StatusCode, bytes.Count(body, []byte(" tok")))
					return
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("wave %d error: %v", wave, err)
		}
	}

	wantMax := int64(transport.DefaultLanes())
	if accepts := cln.accepts.Load(); accepts < 1 || accepts > wantMax {
		t.Fatalf("200 concurrent mux streams used %d Pure-PQ handshakes, want in [1, %d]", accepts, wantMax)
	}
	if loads := tr.tlsLoads.Load(); loads != 1 {
		t.Fatalf("TLS config loaded %d times, want 1", loads)
	}

	beforeDrop := cln.accepts.Load()
	cln.dropAll()
	time.Sleep(25 * time.Millisecond)

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, urlStr, strings.NewReader(`{"stream":false}`))
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("post after server drop failed: %v", err)
	}
	got, rerr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if rerr != nil || resp.StatusCode != http.StatusOK || string(got) != `{"mux_ok":true}` {
		t.Fatalf("unexpected response after reconnect: status=%d body=%q err=%v", resp.StatusCode, string(got), rerr)
	}
	if after := cln.accepts.Load(); after <= beforeDrop {
		t.Fatalf("expected reconnect handshakes > %d, got %d", beforeDrop, after)
	}
}
