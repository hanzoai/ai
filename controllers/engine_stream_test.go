// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//    http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controllers

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/ai/object"
)

type engineStreamResult struct {
	parts            []string
	models           []string
	promptTokens     int
	completionTokens int
	totalTokens      int
	hasUsage         bool
}

func isolateEngineTestRoutingSink(t *testing.T) {
	t.Helper()
	prev := routingEventSink
	routingEventSink = func(object.RoutingEvent) {}
	t.Cleanup(func() { routingEventSink = prev })
}

func TestEngineStreamsAfterPrimary503(t *testing.T) {
	isolateEngineTestRoutingSink(t)

	var calls atomic.Int32
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("Engine received %s %s, want POST /v1/chat/completions", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var request struct {
			Model    string
			Stream   bool
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode Engine request: %v", err)
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		if request.Model != "default" || !request.Stream || len(request.Messages) != 1 ||
			request.Messages[0].Role != "user" || request.Messages[0].Content != "Explain what this code does" {
			t.Errorf("unexpected Engine request: %+v", request)
		}
		streams([]string{"loop", "back"}, 4, 0, 2)(w, 0)
	}))
	t.Cleanup(engine.Close)

	res := streamThroughEngineFallback(t, engine.URL)
	if !slices.Equal(res.parts, []string{"loop", "back"}) {
		t.Errorf("content deltas = %q, want [loop back]", res.parts)
	}
	if len(res.models) == 0 {
		t.Errorf("expected model attribution on streamed chunks, got none")
	}
	for _, m := range res.models {
		if m != "enso-auto" {
			t.Errorf("streamed chunk model = %q, want requested SKU %q", m, "enso-auto")
		}
	}
	if !res.hasUsage || res.promptTokens != 4 || res.completionTokens != 2 || res.totalTokens != 6 {
		t.Errorf("usage = (present=%t prompt=%d completion=%d total=%d), want (true 4 2 6)",
			res.hasUsage, res.promptTokens, res.completionTokens, res.totalTokens)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("Engine received %d calls, want 1", got)
	}
}

func TestEngineNoFallbackAfterPartialStream(t *testing.T) {
	isolateEngineTestRoutingSink(t)

	var engineCalls atomic.Int32
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		engineCalls.Add(1)
		streams([]string{"should-not-run"}, 1, 0, 1)(w, 0)
	}))
	t.Cleanup(engine.Close)

	var primaryCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `data: {"id":"up-1","object":"chat.completion.chunk","created":1,"model":"a-up","choices":[{"index":0,"delta":{"content":"partial"}}]}`+"\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	t.Cleanup(primary.Close)

	restore(t, engineFam)
	engineFam.providerFn = nil
	t.Setenv(engineFam.urlKey, engine.URL)
	t.Setenv(engineFam.keyKey, "")
	pool := spareFamily(t, primary.URL, "unused:free")
	pool.spares = nil

	c, refused := streamTurn(t, freeLaneTo(t, primary.URL), "enso-auto")
	out := drain(t, c)
	if len(refused) != 0 {
		t.Fatalf("unexpected refusals after partial stream: %+v", refused)
	}
	if got := primaryCalls.Load(); got != 1 {
		t.Errorf("primary received %d calls, want 1", got)
	}
	if got := engineCalls.Load(); got != 0 {
		t.Errorf("Engine received %d calls after partial primary stream, want 0", got)
	}
	if !strings.Contains(out, `"partial"`) {
		t.Errorf("caller did not receive already-streamed partial delta:\n%s", out)
	}
	if !strings.Contains(out, `"model":"enso-auto"`) {
		t.Errorf("partial stream chunk did not carry requested model attribution:\n%s", out)
	}
	if strings.Contains(out, "[DONE]") {
		t.Errorf("interrupted stream must not emit [DONE]:\n%s", out)
	}
}

func TestEngineFallbackRespectsCallerCancellation(t *testing.T) {
	isolateEngineTestRoutingSink(t)

	engineEntered := make(chan struct{}, 1)
	engineCancelled := make(chan struct{}, 1)
	release := make(chan struct{})
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case engineEntered <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			select {
			case engineCancelled <- struct{}{}:
			default:
			}
		case <-release:
		}
	}))
	t.Cleanup(func() {
		close(release)
		engine.Close()
	})

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		declines(http.StatusServiceUnavailable, "primary overloaded")(w, 0)
	}))
	t.Cleanup(primary.Close)

	restore(t, engineFam)
	engineFam.providerFn = nil
	t.Setenv(engineFam.urlKey, engine.URL)
	t.Setenv(engineFam.keyKey, "")
	pool := spareFamily(t, primary.URL, "unused:free")
	pool.spares = nil

	body := []byte(`{"model":"enso-auto","stream":true,"messages":[{"role":"user","content":"Explain what this code does"}]}`)
	c := visit(http.MethodPost, "/v1/chat/completions")
	ctx, cancel := context.WithCancel(c.Context())
	defer cancel()
	c.SetContext(ctx)
	c.Fiber().Request().SetBody(body)

	go func() {
		select {
		case <-engineEntered:
			cancel()
		case <-time.After(5 * time.Second):
			cancel()
		}
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)
		c.pipeToFamily(freeLaneTo(t, primary.URL), "chat/completions", "openai", "enso-auto", body, true, 0, "acme", nil, false, nil, time.Now())
	}()

	select {
	case <-engineCancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("Engine request was not cancelled when caller context cancelled")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("pipeToFamily did not return promptly after caller cancellation")
	}
	if out := drain(t, c); strings.Contains(out, "[DONE]") {
		t.Errorf("cancelled fallback stream must not emit [DONE]:\n%s", out)
	}
}

func TestEngineStreamsAfterPrimary503Live(t *testing.T) {
	isolateEngineTestRoutingSink(t)

	endpoint := os.Getenv("HANZO_ENGINE_SMOKE_URL")
	if endpoint == "" {
		t.Skip("set HANZO_ENGINE_SMOKE_URL to a locally running Engine")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback() ||
		u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		t.Fatal("HANZO_ENGINE_SMOKE_URL must be an HTTP origin with a literal loopback IP")
	}

	streamThroughEngineFallback(t, endpoint)
}

func streamThroughEngineFallback(t *testing.T, engineURL string) engineStreamResult {
	t.Helper()

	var calls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		declines(http.StatusServiceUnavailable, "primary overloaded")(w, 0)
	}))
	t.Cleanup(primary.Close)

	restore(t, engineFam)
	engineFam.providerFn = nil
	t.Setenv(engineFam.urlKey, engineURL)
	t.Setenv(engineFam.keyKey, "")
	// Keep the shared pool local and empty, so only Engine can answer the 503.
	pool := spareFamily(t, primary.URL, "unused:free")
	pool.spares = nil

	c, refused := streamTurn(t, freeLaneTo(t, primary.URL), "enso-auto")
	if len(refused) != 0 || answered(c) != http.StatusOK {
		t.Fatalf("status=%d refusals=%+v, want Engine's 200", answered(c), refused)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("primary received %d calls, want 1", got)
	}
	contentType := string(c.Fiber().Response().Header.ContentType())
	if media, _, err := mime.ParseMediaType(contentType); err != nil || media != "text/event-stream" {
		t.Fatalf("Content-Type=%q, want text/event-stream", contentType)
	}

	var res engineStreamResult
	var finished, done bool
	scanner := bufio.NewScanner(strings.NewReader(drain(t, c)))
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data:")
		if !ok {
			continue
		}
		if done {
			t.Fatal("received another data frame after [DONE]")
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			done = true
			continue
		}
		var chunk struct {
			Model   string          `json:"model"`
			Error   json.RawMessage `json:"error"`
			Choices []struct {
				Delta        struct{ Content string } `json:"delta"`
				FinishReason string                   `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
				TotalTokens      int `json:"total_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("invalid SSE JSON: %v", err)
		}
		if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			t.Fatalf("error frame reached the caller: %s", chunk.Error)
		}
		if chunk.Model != "" {
			res.models = append(res.models, chunk.Model)
		}
		if chunk.Usage != nil {
			res.hasUsage = true
			res.promptTokens = chunk.Usage.PromptTokens
			res.completionTokens = chunk.Usage.CompletionTokens
			res.totalTokens = chunk.Usage.TotalTokens
		}
		for _, choice := range chunk.Choices {
			if choice.Delta.Content != "" {
				res.parts = append(res.parts, choice.Delta.Content)
			}
			finished = finished || choice.FinishReason != ""
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read SSE: %v", err)
	}
	if len(res.parts) == 0 || !finished || !done {
		t.Fatalf("incomplete Engine stream: content=%q finish=%t done=%t", res.parts, finished, done)
	}
	return res
}
