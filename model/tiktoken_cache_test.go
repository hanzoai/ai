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

package model

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzoai/go-openai"
	"github.com/openai/openai-go/v2/responses"
	"github.com/pkoukk/tiktoken-go"
)

func TestTiktokenCacheSingletonAndConcurrency(t *testing.T) {
	const workers = 32

	t.Run("repeated_and_concurrent_same_pointer_for_model", func(t *testing.T) {
		first, err := getCachedEncodingForModel("gpt-4")
		if err != nil {
			t.Fatalf("getCachedEncodingForModel(gpt-4) failed: %v", err)
		}
		second, err := getCachedEncodingForModel("gpt-4")
		if err != nil {
			t.Fatalf("second getCachedEncodingForModel(gpt-4) failed: %v", err)
		}
		if first != second {
			t.Fatalf("expected identical pointer on repeated calls, got %p vs %p", first, second)
		}

		// Models mapping to the same BPE encoding must share the same singleton.
		gpt35, err := getCachedEncodingForModel("gpt-3.5-turbo")
		if err != nil {
			t.Fatalf("getCachedEncodingForModel(gpt-3.5-turbo) failed: %v", err)
		}
		cl100k, err := getCachedEncoding(tiktoken.MODEL_CL100K_BASE)
		if err != nil {
			t.Fatalf("getCachedEncoding(cl100k_base) failed: %v", err)
		}
		if first != gpt35 || first != cl100k {
			t.Fatalf("expected gpt-4 (%p), gpt-3.5-turbo (%p), and cl100k_base (%p) to share one singleton", first, gpt35, cl100k)
		}

		results := make([]*tiktoken.Tiktoken, workers)
		tokenCounts := make([]int, workers)
		errs := make([]error, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := range workers {
			go func(idx int) {
				defer wg.Done()
				<-start
				enc, err := getCachedEncodingForModel("gpt-4")
				if err != nil {
					errs[idx] = err
					return
				}
				results[idx] = enc
				tokenCounts[idx] = len(enc.Encode("The quick brown fox jumps over the lazy dog. 你好世界! 🚀", nil, nil))
			}(i)
		}
		close(start)
		wg.Wait()

		wantTokens := len(first.Encode("The quick brown fox jumps over the lazy dog. 你好世界! 🚀", nil, nil))
		for i := range workers {
			if errs[i] != nil {
				t.Fatalf("worker %d returned error: %v", i, errs[i])
			}
			if results[i] != first {
				t.Fatalf("worker %d got pointer %p, want %p", i, results[i], first)
			}
			if tokenCounts[i] != wantTokens {
				t.Fatalf("worker %d token count = %d, want %d", i, tokenCounts[i], wantTokens)
			}
		}
	})

	t.Run("concurrent_o200k_base_and_gpt4o_same_pointer", func(t *testing.T) {
		results := make([]*tiktoken.Tiktoken, workers)
		errs := make([]error, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := range workers {
			go func(idx int) {
				defer wg.Done()
				<-start
				var enc *tiktoken.Tiktoken
				var err error
				if idx%2 == 0 {
					enc, err = getCachedEncodingForModel("gpt-4o")
				} else {
					enc, err = getCachedEncoding(tiktoken.MODEL_O200K_BASE)
				}
				results[idx] = enc
				errs[idx] = err
			}(i)
		}
		close(start)
		wg.Wait()

		var expected *tiktoken.Tiktoken
		for i := range workers {
			if errs[i] != nil {
				t.Fatalf("worker %d returned error: %v", i, errs[i])
			}
			if results[i] == nil {
				t.Fatalf("worker %d returned nil encoder", i)
			}
			if expected == nil {
				expected = results[i]
			} else if results[i] != expected {
				t.Fatalf("worker %d got pointer %p, want %p", i, results[i], expected)
			}
		}
	})
}

func TestTiktokenCacheSingleflightConstructsExactlyOnce(t *testing.T) {
	const workers = 32

	realEnc, err := getCachedEncoding(tiktoken.MODEL_CL100K_BASE)
	if err != nil {
		t.Fatalf("failed to load baseline encoder: %v", err)
	}

	t.Run("encoding_path_cold_thundering_herd", func(t *testing.T) {
		var loadCalls atomic.Int32
		cache := &tiktokenCache{
			loadEncoding: func(encoding string) (*tiktoken.Tiktoken, error) {
				loadCalls.Add(1)
				time.Sleep(15 * time.Millisecond)
				return realEnc, nil
			},
			loadForModel: func(model string) (*tiktoken.Tiktoken, error) {
				t.Errorf("unexpected loadForModel call for %q", model)
				return nil, errors.New("unexpected")
			},
		}

		results := make([]*tiktoken.Tiktoken, workers)
		errs := make([]error, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := range workers {
			go func(idx int) {
				defer wg.Done()
				<-start
				if idx%2 == 0 {
					results[idx], errs[idx] = cache.getForModel("gpt-4")
				} else {
					results[idx], errs[idx] = cache.getEncoding(tiktoken.MODEL_CL100K_BASE)
				}
			}(i)
		}
		close(start)
		wg.Wait()

		if got := loadCalls.Load(); got != 1 {
			t.Fatalf("expected CoreBPE loader to run exactly once, got %d calls", got)
		}
		for i := range workers {
			if errs[i] != nil {
				t.Fatalf("worker %d error: %v", i, errs[i])
			}
			if results[i] != realEnc {
				t.Fatalf("worker %d pointer = %p, want %p", i, results[i], realEnc)
			}
		}
	})

	t.Run("model_fallback_path_cold_thundering_herd", func(t *testing.T) {
		var loadCalls atomic.Int32
		cache := &tiktokenCache{
			loadEncoding: func(encoding string) (*tiktoken.Tiktoken, error) {
				t.Errorf("unexpected loadEncoding call for %q", encoding)
				return nil, errors.New("unexpected")
			},
			loadForModel: func(model string) (*tiktoken.Tiktoken, error) {
				loadCalls.Add(1)
				time.Sleep(15 * time.Millisecond)
				return realEnc, nil
			},
		}

		results := make([]*tiktoken.Tiktoken, workers)
		errs := make([]error, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := range workers {
			go func(idx int) {
				defer wg.Done()
				<-start
				results[idx], errs[idx] = cache.getForModel("custom-future-model")
			}(i)
		}
		close(start)
		wg.Wait()

		if got := loadCalls.Load(); got != 1 {
			t.Fatalf("expected fallback model loader to run exactly once, got %d calls", got)
		}
		for i := range workers {
			if errs[i] != nil {
				t.Fatalf("worker %d error: %v", i, errs[i])
			}
			if results[i] != realEnc {
				t.Fatalf("worker %d pointer = %p, want %p", i, results[i], realEnc)
			}
		}
	})
}

func TestTiktokenCacheDoesNotCacheErrors(t *testing.T) {
	realEnc, err := getCachedEncoding(tiktoken.MODEL_CL100K_BASE)
	if err != nil {
		t.Fatalf("failed to load baseline encoder: %v", err)
	}

	t.Run("transient_encoding_error_recovers", func(t *testing.T) {
		var attempts atomic.Int32
		sentinelErr := errors.New("transient BPE fetch error")
		cache := &tiktokenCache{
			loadEncoding: func(encoding string) (*tiktoken.Tiktoken, error) {
				if attempts.Add(1) == 1 {
					return nil, sentinelErr
				}
				return realEnc, nil
			},
			loadForModel: tiktoken.EncodingForModel,
		}

		if got, err := cache.getEncoding("cl100k_base"); !errors.Is(err, sentinelErr) || got != nil {
			t.Fatalf("attempt 1: got (%p, %v), want (nil, %v)", got, err, sentinelErr)
		}

		got2, err := cache.getEncoding("cl100k_base")
		if err != nil || got2 != realEnc {
			t.Fatalf("attempt 2: got (%p, %v), want (%p, nil)", got2, err, realEnc)
		}

		got3, err := cache.getEncoding("cl100k_base")
		if err != nil || got3 != realEnc {
			t.Fatalf("attempt 3: got (%p, %v), want (%p, nil)", got3, err, realEnc)
		}

		if got := attempts.Load(); got != 2 {
			t.Fatalf("expected 2 total loader calls (1 failed + 1 cached success), got %d", got)
		}
	})

	t.Run("transient_model_error_recovers", func(t *testing.T) {
		var attempts atomic.Int32
		sentinelErr := errors.New("transient model error")
		cache := &tiktokenCache{
			loadEncoding: tiktoken.GetEncoding,
			loadForModel: func(model string) (*tiktoken.Tiktoken, error) {
				if attempts.Add(1) == 1 {
					return nil, sentinelErr
				}
				return realEnc, nil
			},
		}

		if got, err := cache.getForModel("transient-custom-model"); !errors.Is(err, sentinelErr) || got != nil {
			t.Fatalf("attempt 1: got (%p, %v), want (nil, %v)", got, err, sentinelErr)
		}

		got2, err := cache.getForModel("transient-custom-model")
		if err != nil || got2 != realEnc {
			t.Fatalf("attempt 2: got (%p, %v), want (%p, nil)", got2, err, realEnc)
		}

		got3, err := cache.getForModel("transient-custom-model")
		if err != nil || got3 != realEnc {
			t.Fatalf("attempt 3: got (%p, %v), want (%p, nil)", got3, err, realEnc)
		}

		if got := attempts.Load(); got != 2 {
			t.Fatalf("expected 2 total loader calls, got %d", got)
		}
	})

	t.Run("invalid_encoding_and_model_return_errors", func(t *testing.T) {
		if _, err := getCachedEncoding("definitely_invalid_encoding"); err == nil {
			t.Fatal("expected error for invalid encoding")
		}
		if _, err := getCachedEncodingForModel("definitely-invalid-model"); err == nil {
			t.Fatal("expected error for invalid model")
		}
	})
}

func TestTiktokenCachedTokenCountsMatchUncached(t *testing.T) {
	prompts := []string{
		"",
		"Hello, world!",
		"The quick brown fox jumps over the lazy dog. 1234567890",
		"func main() { fmt.Println(\"hanzo ai tiktoken\") }",
		"你好，世界！こんにちは世界！🚀✨",
	}
	models := []string{
		"gpt-4",
		"gpt-3.5-turbo",
		"gpt-4o",
		"gpt-4o-mini",
		"claude-sonnet-4-6",
	}

	for _, m := range models {
		uncached, err := tiktoken.EncodingForModel(getCompatibleModel(m))
		if err != nil {
			t.Fatalf("uncached tiktoken.EncodingForModel(%q) failed: %v", m, err)
		}

		for _, prompt := range prompts {
			got, err := GetTokenSize(m, prompt)
			if err != nil {
				t.Fatalf("GetTokenSize(%q, %q) failed: %v", m, prompt, err)
			}
			want := len(uncached.Encode(prompt, nil, nil))
			if got != want {
				t.Fatalf("GetTokenSize(%q, %q) = %d, want %d", m, prompt, got, want)
			}
		}

		chatMsgs := []openai.ChatCompletionMessage{
			{Role: openai.ChatMessageRoleSystem, Content: "You are a helpful assistant."},
			{Role: openai.ChatMessageRoleUser, Name: "alice", Content: "Summarize Hanzo AI in one sentence."},
			{Role: openai.ChatMessageRoleAssistant, Content: "Hanzo AI builds frontier models and agent infrastructure."},
		}
		gotChat, err := OpenaiNumTokensFromMessages(chatMsgs, m)
		if err != nil {
			t.Fatalf("OpenaiNumTokensFromMessages(%q) failed: %v", m, err)
		}
		tokensPerMessage, tokensPerName := getModelTokenCounts(getCompatibleModel(m))
		wantChat := 3
		for _, msg := range chatMsgs {
			wantChat += tokensPerMessage
			wantChat += len(uncached.Encode(msg.Content, nil, nil))
			wantChat += len(uncached.Encode(msg.Role, nil, nil))
			wantChat += len(uncached.Encode(msg.Name, nil, nil))
			if msg.Name != "" {
				wantChat += tokensPerName
			}
		}
		if gotChat != wantChat {
			t.Fatalf("OpenaiNumTokensFromMessages(%q) = %d, want %d", m, gotChat, wantChat)
		}

		respMsgs := responses.ResponseInputParam{
			{
				OfMessage: &responses.EasyInputMessageParam{
					Role: responses.EasyInputMessageRoleUser,
					Content: responses.EasyInputMessageContentUnionParam{
						OfInputItemContentList: responses.ResponseInputMessageContentListParam{
							{
								OfInputText: &responses.ResponseInputTextParam{
									Text: "Count these response tokens accurately!",
								},
							},
						},
					},
				},
			},
		}
		gotResp, err := openaiNumTokensFromMessages(respMsgs, m)
		if err != nil {
			t.Fatalf("openaiNumTokensFromMessages(%q) failed: %v", m, err)
		}
		wantResp := tokensPerMessage +
			len(uncached.Encode("Count these response tokens accurately!", nil, nil)) +
			len(uncached.Encode(string(responses.EasyInputMessageRoleUser), nil, nil)) + 3
		if gotResp != wantResp {
			t.Fatalf("openaiNumTokensFromMessages(%q) = %d, want %d", m, gotResp, wantResp)
		}
	}
}

func BenchmarkOpenaiNumTokensFromMessages_Cached(b *testing.B) {
	msgs := []openai.ChatCompletionMessage{
		{Role: openai.ChatMessageRoleSystem, Content: "You are a helpful assistant."},
		{Role: openai.ChatMessageRoleUser, Content: "Summarize Hanzo AI cloud architecture in two concise sentences."},
	}
	if _, err := OpenaiNumTokensFromMessages(msgs, "gpt-4o"); err != nil {
		b.Fatalf("warmup failed: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if n, err := OpenaiNumTokensFromMessages(msgs, "gpt-4o"); err != nil || n == 0 {
			b.Fatalf("OpenaiNumTokensFromMessages: n=%d err=%v", n, err)
		}
	}
}

func BenchmarkOpenaiNumTokensFromMessages_UncachedBaseline(b *testing.B) {
	msgs := []openai.ChatCompletionMessage{
		{Role: openai.ChatMessageRoleSystem, Content: "You are a helpful assistant."},
		{Role: openai.ChatMessageRoleUser, Content: "Summarize Hanzo AI cloud architecture in two concise sentences."},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tkm, err := tiktoken.EncodingForModel("gpt-4o")
		if err != nil {
			b.Fatalf("EncodingForModel: %v", err)
		}
		n := 3
		for _, m := range msgs {
			n += 3 + len(tkm.Encode(m.Content, nil, nil)) + len(tkm.Encode(m.Role, nil, nil))
		}
		if n == 0 {
			b.Fatal("zero tokens")
		}
	}
}

func BenchmarkGetCachedEncodingForModel(b *testing.B) {
	if _, err := GetCachedEncodingForModel("gpt-4o"); err != nil {
		b.Fatalf("warmup failed: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if enc, err := GetCachedEncodingForModel("gpt-4o"); err != nil || enc == nil {
			b.Fatalf("GetCachedEncodingForModel: err=%v", err)
		}
	}
}
