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
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	openai "github.com/hanzoai/go-openai"
	iam "hanzo.ai/ai/internal/iam"
	"hanzo.ai/ai/object"
)

func TestForwardRelayPropagatesRequestIDAndCFRayToLedgerAndSpan(t *testing.T) {
	const (
		clientReqID = "req-edge-1282-fwd"
		cfRay       = "8f0012345678abcd-SJC"
	)
	usageChunk := "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":4,\"total_tokens\":14}}\n\n"
	stopChunk := "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"

	for _, tc := range []struct {
		name        string
		stream      bool
		body        string
		wantOutcome streamDeliveryOutcome
	}{
		{
			name:        "streamed terminal",
			stream:      true,
			body:        usageChunk + chunkOf("answer") + stopChunk + "data: [DONE]\n\n",
			wantOutcome: streamTerminal,
		},
		{
			name:        "streamed upstream incomplete",
			stream:      true,
			body:        usageChunk + chunkOf("partial"),
			wantOutcome: streamUpstreamIncomplete,
		},
		{
			name:        "buffered omits delivery outcome",
			stream:      false,
			body:        `{"id":"up-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`,
			wantOutcome: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var events []object.UsageEvent
			prev := object.UsageRecorder()
			object.SetUsageRecorder(func(_ context.Context, u object.UsageEvent) error {
				mu.Lock()
				events = append(events, u)
				mu.Unlock()
				return nil
			})
			t.Cleanup(func() { object.SetUsageRecorder(prev) })

			c := visit(http.MethodPost, "/v1/chat/completions")
			c.Fiber().Request().Header.Set("X-Request-Id", clientReqID)
			c.Fiber().Request().Header.Set("CF-Ray", cfRay)

			alice := &iam.User{Owner: "acme", Name: "alice"}
			snap := c.takeSnapshot(alice)
			if snap.requestID != clientReqID || snap.cfRay != cfRay {
				t.Fatalf("takeSnapshot = (%q, %q), want (%q, %q)", snap.requestID, snap.cfRay, clientReqID, cfRay)
			}

			prov := &object.Provider{Owner: "admin", Name: "openai", Type: "OpenAI", ProviderUrl: "https://api.openai.com/v1"}
			p := pass{
				req:   &openai.ChatCompletionRequest{Model: "gpt-4o-mini", Stream: tc.stream},
				user:  alice,
				id:    "internal-fwd-id",
				start: time.Now(),
			}

			if tc.stream {
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}
				c.deliver(p, candidate{provider: "openai", upstream: "gpt-4o-mini"}, prov, resp, nil, snap)
				// Drain the fasthttp stream writer so settle runs.
				var drained strings.Builder
				if bw := c.Fiber().Response().BodyStream(); bw != nil {
					_, _ = io.Copy(&drained, bw)
				} else {
					_ = c.Fiber().Response().BodyWriteTo(&drained)
				}
			} else {
				c.deliver(p, candidate{provider: "openai", upstream: "gpt-4o-mini"}, prov, nil, []byte(tc.body), snap)
			}

			mu.Lock()
			gotEvents := append([]object.UsageEvent(nil), events...)
			mu.Unlock()
			if len(gotEvents) != 1 {
				t.Fatalf("recorded %d usage events, want 1", len(gotEvents))
			}
			ev := gotEvents[0]
			if ev.RequestID != clientReqID {
				t.Fatalf("UsageEvent.RequestID = %q, want %q", ev.RequestID, clientReqID)
			}
			if ev.Ref == "" || ev.Ref == clientReqID {
				t.Fatalf("UsageEvent.Ref = %q, want server-minted ref distinct from caller X-Request-Id", ev.Ref)
			}

			// Verify span attributes and warehouse row agree on the correlation IDs.
			rec := &usageRecord{
				Owner:           "acme",
				Organization:    "acme",
				Model:           "gpt-4o-mini",
				Provider:        "openai",
				Status:          "success",
				Stream:          tc.stream,
				RequestID:       p.id,
				ClientRequestID: snap.requestID,
				CFRay:           snap.cfRay,
				delivery:        tc.wantOutcome,
			}
			attrs := attrMap(buildGenAISpanFields(rec, 0, 0, nil, nil, nil, false).attrs)
			if got := attrs["hanzo.request_id"].AsString(); got != clientReqID {
				t.Fatalf("span hanzo.request_id = %q, want %q", got, clientReqID)
			}
			if got := attrs["hanzo.cf_ray"].AsString(); got != cfRay {
				t.Fatalf("span hanzo.cf_ray = %q, want %q", got, cfRay)
			}
			if tc.wantOutcome == "" {
				if _, ok := attrs["hanzo.stream.delivery_outcome"]; ok {
					t.Fatal("buffered span must omit hanzo.stream.delivery_outcome")
				}
			} else if got := attrs["hanzo.stream.delivery_outcome"].AsString(); got != string(tc.wantOutcome) {
				t.Fatalf("span hanzo.stream.delivery_outcome = %q, want %q", got, tc.wantOutcome)
			}
		})
	}
}

func TestZenStreamDeliveryOutcomeAndLedgerCorrelation(t *testing.T) {
	const (
		clientReqID = "req-edge-1282-zen"
		cfRay       = "8f00deadbeef1234-LAX"
	)
	usage := "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":6,\"total_tokens\":18}}\n\n"
	stop := "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"

	for _, tc := range []struct {
		name  string
		tail  string
		close bool
		want  streamDeliveryOutcome
	}{
		{"terminal done", "data: [DONE]\n\n", false, streamTerminal},
		{"terminal finish without done", stop, false, streamTerminal},
		{"upstream incomplete", "", false, streamUpstreamIncomplete},
		{"downstream closed", stop, true, streamDownstreamClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dst io.Writer
			var buf strings.Builder
			if tc.close {
				dst = &hungUp{left: 1}
			} else {
				dst = &buf
			}
			bw := bufio.NewWriterSize(dst, 16)
			tk, _, _, _, outcome := relayZenStreamDelivery(bw, strings.NewReader(usage+chunkOf("hello world")+tc.tail), nil, nil)
			if outcome != tc.want {
				t.Fatalf("relayZenStreamDelivery outcome = %q, want %q", outcome, tc.want)
			}

			var mu sync.Mutex
			var events []object.UsageEvent
			prev := object.UsageRecorder()
			object.SetUsageRecorder(func(_ context.Context, u object.UsageEvent) error {
				mu.Lock()
				events = append(events, u)
				mu.Unlock()
				return nil
			})
			t.Cleanup(func() { object.SetUsageRecorder(prev) })

			c := visit(http.MethodPost, "/v1/chat/completions")
			alice := &iam.User{Owner: "acme", Name: "alice"}
			w := whence{
				ledger:    "acme",
				ip:        c.Fiber().IP(),
				requestID: clientReqID,
				cfRay:     cfRay,
				ctx:       c.Context(),
			}
			sv := serving{delivery: outcome}
			recordFamilyUsage(w, openrouterFam, "openrouter/auto", "", nil, &mark{speaks: chatShape}, alice, true, true, "internal-zen-id", tk, sv, time.Now(), nil, "success", "")

			mu.Lock()
			gotEvents := append([]object.UsageEvent(nil), events...)
			mu.Unlock()
			if len(gotEvents) != 1 {
				t.Fatalf("recorded %d usage events, want 1", len(gotEvents))
			}
			if gotEvents[0].RequestID != clientReqID {
				t.Fatalf("UsageEvent.RequestID = %q, want %q", gotEvents[0].RequestID, clientReqID)
			}
			if gotEvents[0].Ref == "" || gotEvents[0].Ref == clientReqID {
				t.Fatalf("UsageEvent.Ref = %q, want server-minted ref distinct from caller X-Request-Id", gotEvents[0].Ref)
			}

			rec := &usageRecord{
				Owner:           "acme",
				Organization:    "acme",
				Model:           "openrouter/auto",
				Provider:        "openrouter",
				Status:          "success",
				Stream:          true,
				RequestID:       "internal-zen-id",
				ClientRequestID: w.requestID,
				CFRay:           w.cfRay,
				delivery:        sv.delivery,
			}
			attrs := attrMap(buildGenAISpanFields(rec, 0, 0, nil, nil, nil, false).attrs)
			if got := attrs["hanzo.stream.delivery_outcome"].AsString(); got != string(tc.want) {
				t.Fatalf("span hanzo.stream.delivery_outcome = %q, want %q", got, tc.want)
			}
			if got := attrs["hanzo.request_id"].AsString(); got != clientReqID {
				t.Fatalf("span hanzo.request_id = %q, want %q", got, clientReqID)
			}
			if got := attrs["hanzo.cf_ray"].AsString(); got != cfRay {
				t.Fatalf("span hanzo.cf_ray = %q, want %q", got, cfRay)
			}
		})
	}
}
