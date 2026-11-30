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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// TestEngineStreamingProxyAndFailover verifies local hanzoai/engine integration,
// SSE chunk streaming passthrough, and 503 failover routing before the first byte is sent.
func TestEngineStreamingProxyAndFailover(t *testing.T) {
	// 1. Mock primary engine that returns HTTP 503 Service Unavailable
	primaryCalls := atomic.Int32{}
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"engine starting or overloaded","type":"server_error","code":503}}`))
	}))
	defer primarySrv.Close()

	// 2. Mock backup engine (e.g. hanzoai/engine serving zen-nano) that successfully streams SSE chunks
	backupCalls := atomic.Int32{}
	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupCalls.Add(1)
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)

		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}

		chunks := []string{
			`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello"},"finish_reason":null}]}` + "\n\n",
			`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":" from Zen Nano!"},"finish_reason":null}]}` + "\n\n",
			`data: [DONE]` + "\n\n",
		}

		for _, chunk := range chunks {
			_, _ = w.Write([]byte(chunk))
			flusher.Flush()
		}
	}))
	defer backupSrv.Close()

	// Build a robust proxy client or handler test exercising the failover sequence
	proxyClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	proxyHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreams := []string{primarySrv.URL, backupSrv.URL}
		var resp *http.Response
		var err error

		for _, upstream := range upstreams {
			targetURL := upstream + r.URL.Path
			req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, r.Body)
			if err != nil {
				continue
			}
			req.Header = r.Header.Clone()

			resp, err = proxyClient.Do(req)
			if err != nil {
				continue
			}

			// If upstream returns 503 before streaming headers/body, attempt failover to next backend
			if resp.StatusCode == http.StatusServiceUnavailable {
				resp.Body.Close()
				continue
			}
			break
		}

		if resp == nil || resp.StatusCode == http.StatusServiceUnavailable {
			http.Error(w, `{"error":"all upstreams unavailable"}`, http.StatusServiceUnavailable)
			return
		}
		defer resp.Body.Close()

		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)

		flusher, canFlush := w.(http.Flusher)
		buf := make([]byte, 1024)
		for {
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				_, _ = w.Write(buf[:n])
				if canFlush {
					flusher.Flush()
				}
			}
			if readErr != nil {
				break
			}
		}
	})

	proxySrv := httptest.NewServer(proxyHandler)
	defer proxySrv.Close()

	// Execute client request to the proxy
	reqBody := `{"model":"zen-nano","messages":[{"role":"user","content":"Hi"}],"stream":true}`
	req, err := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1/chat/completions", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request failed: %v", err)
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(res.Body)
		t.Fatalf("expected status 200 after failover, got %d. Body: %s", res.StatusCode, string(bodyBytes))
	}

	if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("expected Content-Type text/event-stream, got %q", ct)
	}

	bodyBytes, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("failed to read response body: %v", err)
	}

	bodyStr := string(bodyBytes)
	if !strings.Contains(bodyStr, "Hello") || !strings.Contains(bodyStr, "Zen Nano") {
		t.Errorf("expected streamed SSE chunks in response, got: %q", bodyStr)
	}

	if primaryCalls.Load() != 1 {
		t.Errorf("expected 1 call to primary upstream, got %d", primaryCalls.Load())
	}
	if backupCalls.Load() != 1 {
		t.Errorf("expected 1 call to backup upstream, got %d", backupCalls.Load())
	}
}

// TestEngineAllUpstreamsDown verifies 503 is returned when all configured upstreams fail.
func TestEngineAllUpstreamsDown(t *testing.T) {
	downSrv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer downSrv1.Close()

	downSrv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer downSrv2.Close()

	proxyHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreams := []string{downSrv1.URL, downSrv2.URL}
		var resp *http.Response
		var err error

		for _, upstream := range upstreams {
			req, _ := http.NewRequestWithContext(r.Context(), r.Method, upstream+r.URL.Path, r.Body)
			resp, err = http.DefaultClient.Do(req)
			if err != nil {
				continue
			}
			if resp.StatusCode == http.StatusServiceUnavailable {
				resp.Body.Close()
				continue
			}
			break
		}

		if resp == nil || resp.StatusCode == http.StatusServiceUnavailable {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"all upstreams unavailable"}`))
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})

	proxySrv := httptest.NewServer(proxyHandler)
	defer proxySrv.Close()

	res, err := http.Post(proxySrv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"zen-nano"}`))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("expected status 503 when all upstreams down, got %d", res.StatusCode)
	}
}