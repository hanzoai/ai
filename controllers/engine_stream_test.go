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
	"encoding/json"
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
)

func TestEngineStreamsAfterPrimary503(t *testing.T) {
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

	parts := streamThroughEngineFallback(t, engine.URL)
	if !slices.Equal(parts, []string{"loop", "back"}) {
		t.Errorf("content deltas = %q, want [loop back]", parts)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("Engine received %d calls, want 1", got)
	}
}

func TestEngineStreamsAfterPrimary503Live(t *testing.T) {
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

func streamThroughEngineFallback(t *testing.T, engineURL string) []string {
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

	var parts []string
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
			Error   json.RawMessage
			Choices []struct {
				Delta        struct{ Content string }
				FinishReason string `json:"finish_reason"`
			}
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("invalid SSE JSON: %v", err)
		}
		if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			t.Fatalf("error frame reached the caller: %s", chunk.Error)
		}
		for _, choice := range chunk.Choices {
			if choice.Delta.Content != "" {
				parts = append(parts, choice.Delta.Content)
			}
			finished = finished || choice.FinishReason != ""
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read SSE: %v", err)
	}
	if len(parts) == 0 || !finished || !done {
		t.Fatalf("incomplete Engine stream: content=%q finish=%t done=%t", parts, finished, done)
	}
	return parts
}
