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

// early_open.go — a request whose vendor has not answered is answered for it.
//
// A reasoning model behind a vendor that sends its status only with its first byte
// can keep the caller waiting past the edge's limit (about 100 s), after which the
// edge answers 524 and the caller never learns that the model went on generating and
// was billed. For a streamed or assembled chat request, when the vendor has not
// answered within earlyWait, the request is answered then: a 200 event stream that
// carries SSE keep-alive comments until the vendor does answer, and then its bytes.
//
// What that costs, stated once: once the caller's answer is open its status is 200
// for good, so a vendor that then fails reaches the caller as an OpenAI-style error
// frame inside the stream (a streamed answer) or as the error object that replaces an
// assembled answer's body. A request the gateway refuses before any vendor is asked
// (authentication, balance, access, plan) never gets here and keeps its own status.
// A vendor that answered inside earlyWait is relayed exactly as before, status
// included, and so can still be moved to another route.
//
// Only a vendor's route is opened early. A Hanzo family answers a committed plan with
// headers and a trailer the caller's settlement reads (awaitCommitted), which an
// answer opened here could not carry; it keeps its own keep-alive path.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// earlyWait is how long a vendor may take to answer before the caller's answer is
// opened for it. It sits well inside the edge's limit.
var earlyWait = 15 * time.Second

// keepAlive is the SSE comment an open answer sends while its vendor is silent.
var keepAlive = []byte(": keep-alive\n\n")

type vendorAnswer struct {
	resp *http.Response
	err  error
}

// early runs send and, when it has not returned by earlyWait, returns an open 200
// event stream in its place that carries the vendor's answer once it comes.
func early(send func() (*http.Response, error)) (*http.Response, error) {
	done := make(chan vendorAnswer, 1)
	go func() {
		r, err := send()
		done <- vendorAnswer{r, err}
	}()
	wait := time.NewTimer(earlyWait)
	defer wait.Stop()
	select {
	case s := <-done:
		return s.resp, s.err
	case <-wait.C:
	}
	pr, pw := io.Pipe()
	open := &http.Response{
		Status: "200 OK", StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr, Trailer: http.Header{},
	}
	go relayEarly(pw, done)
	return open, nil
}

// carry keeps the open answer alive until the vendor's answer arrives, then relays
// it line by line, keeping it alive through any silence in the middle too.
func relayEarly(pw *io.PipeWriter, done <-chan vendorAnswer) {
	var mu sync.Mutex
	var last time.Time
	put := func(b []byte) error {
		mu.Lock()
		defer mu.Unlock()
		_, err := pw.Write(b)
		last = time.Now()
		return err
	}
	var s vendorAnswer
	beat := time.NewTicker(heartbeat)
	defer beat.Stop()
wait:
	for {
		select {
		case s = <-done:
			break wait
		case <-beat.C:
			if put(keepAlive) != nil {
				// The caller left. The vendor is hung up on when its answer arrives, so
				// its model stops.
				go func() {
					if s := <-done; s.resp != nil && s.resp.Body != nil {
						_ = s.resp.Body.Close()
					}
				}()
				return
			}
		}
	}
	if s.err != nil || s.resp == nil {
		msg := "the model could not be reached"
		if s.err != nil {
			msg = s.err.Error()
		}
		_ = put(errorFrame(msg))
		_ = pw.Close()
		return
	}
	defer s.resp.Body.Close()
	if s.resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(s.resp.Body, 1<<16))
		_ = put(sseFrame(errorBody(b, s.resp.StatusCode)))
		_ = pw.Close()
		return
	}
	if !eventStream(s.resp) {
		// A vendor that answered a stream request whole: said as the one chunk it is.
		b, _ := io.ReadAll(s.resp.Body)
		_ = put(wholeAsChunk(b))
		_ = pw.Close()
		return
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(heartbeat)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				mu.Lock()
				quiet := time.Since(last) >= heartbeat
				mu.Unlock()
				if quiet && put(keepAlive) != nil {
					_ = s.resp.Body.Close()
					return
				}
			}
		}
	}()
	br := bufio.NewReaderSize(s.resp.Body, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			if put(line) != nil {
				return // the caller left: the deferred close hangs up on the vendor
			}
		}
		if err != nil {
			_ = pw.Close()
			return
		}
	}
}

// errorBody is the error object a vendor's refusal states, or one made of its status.
func errorBody(b []byte, status int) []byte {
	if whole := bytes.TrimSpace(b); errorObject(whole) {
		return whole
	}
	out, _ := json.Marshal(map[string]any{"error": map[string]any{
		"message": fmt.Sprintf("the model answered %d", status), "type": "upstream_error", "code": status}})
	return out
}

func errorFrame(msg string) []byte {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error"}})
	return sseFrame(b)
}

func sseFrame(payload []byte) []byte {
	return append(append([]byte("data: "), payload...), '\n', '\n')
}

// wholeAsChunk says a whole chat completion as the one stream chunk carrying the
// same message and usage, so the answer is relayed and billed like any stream's.
func wholeAsChunk(b []byte) []byte {
	var in struct {
		ID      string          `json:"id"`
		Model   string          `json:"model"`
		Created int64           `json:"created"`
		Usage   json.RawMessage `json:"usage"`
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			Message struct {
				Content          string          `json:"content"`
				ReasoningContent string          `json:"reasoning_content"`
				Reasoning        string          `json:"reasoning"`
				ToolCalls        json.RawMessage `json:"tool_calls"`
			} `json:"message"`
			Finish string `json:"finish_reason"`
		} `json:"choices"`
	}
	if json.Unmarshal(bytes.TrimSpace(b), &in) != nil || len(in.Error) > 0 && string(in.Error) != "null" {
		return sseFrame(errorBody(b, http.StatusBadGateway))
	}
	type delta struct {
		Content          string          `json:"content,omitempty"`
		ReasoningContent string          `json:"reasoning_content,omitempty"`
		ToolCalls        json.RawMessage `json:"tool_calls,omitempty"`
	}
	type choice struct {
		Index  int    `json:"index"`
		Delta  delta  `json:"delta"`
		Finish string `json:"finish_reason,omitempty"`
	}
	chunk := map[string]any{"id": in.ID, "object": "chat.completion.chunk", "created": in.Created, "model": in.Model}
	var cs []choice
	for i, c := range in.Choices {
		rc := c.Message.ReasoningContent + c.Message.Reasoning
		cs = append(cs, choice{i, delta{c.Message.Content, rc, c.Message.ToolCalls}, c.Finish})
	}
	chunk["choices"] = cs
	if len(in.Usage) > 0 {
		chunk["usage"] = in.Usage
	}
	out, _ := json.Marshal(chunk)
	return append(sseFrame(out), []byte("data: [DONE]\n\n")...)
}

// outlives is the context a settlement runs on: the request's values with none of its
// cancellation. A client that leaves, an edge that gives up and answers 524, or a
// server that is shutting down does not stop the answer the vendor went on to
// generate from being billed.
func outlives(ctx context.Context) context.Context { return context.WithoutCancel(ctx) }
