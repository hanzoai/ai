package controllers

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func fastBeats(t *testing.T) {
	t.Helper()
	w, h := earlyWait, heartbeat
	earlyWait, heartbeat = 20*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { earlyWait, heartbeat = w, h })
}

func streamResp(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func late(r *http.Response, err error) func() (*http.Response, error) {
	return func() (*http.Response, error) { time.Sleep(80 * time.Millisecond); return r, err }
}

func TestAVendorThatAnswersInTimeIsRelayedAsItIs(t *testing.T) {
	fastBeats(t)
	want := &http.Response{StatusCode: 429, Header: http.Header{}, Body: http.NoBody}
	got, err := early(func() (*http.Response, error) { return want, nil })
	if err != nil || got != want {
		t.Fatalf("got %v %v, want the vendor's own 429 untouched", got, err)
	}
}

func TestASlowVendorIsAnsweredForWithKeepAlivesThenRelayed(t *testing.T) {
	fastBeats(t)
	got, _ := early(late(streamResp("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"), nil))
	if got.StatusCode != 200 || !eventStream(got) {
		t.Fatalf("want an open 200 event stream, got %d %v", got.StatusCode, got.Header)
	}
	b, _ := io.ReadAll(got.Body)
	s := string(b)
	if !strings.HasPrefix(s, ": keep-alive") {
		t.Fatalf("stream opened with %q, want keep-alives while the vendor was silent", s)
	}
	if !strings.Contains(s, `"content":"hi"`) || !strings.Contains(s, "[DONE]") {
		t.Fatalf("the vendor's answer is missing from %q", s)
	}
}

func TestASlowVendorThatFailsIsAnErrorFrameInTheOpenAnswer(t *testing.T) {
	fastBeats(t)
	for name, f := range map[string]func() (*http.Response, error){
		"refused": late(&http.Response{StatusCode: 502, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("bad gateway"))}, nil),
		"error":   late(nil, errors.New("connection reset")),
	} {
		got, _ := early(f)
		b, _ := io.ReadAll(got.Body)
		if !strings.Contains(string(b), `data: {"error"`) {
			t.Errorf("%s: %q carries no error frame", name, b)
		}
	}
}

// The caller leaving hangs up on the vendor so its model stops.
func TestAClientThatLeavesHangsUpOnTheVendor(t *testing.T) {
	fastBeats(t)
	closed := make(chan struct{})
	vendor := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
		Body: closer{strings.NewReader(": x\n\n"), func() { close(closed) }}}
	got, _ := early(late(vendor, nil))
	_ = got.Body.Close()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the vendor was never hung up on")
	}
}

type closer struct {
	io.Reader
	f func()
}

func (c closer) Close() error { c.f(); return nil }

// Whatever opened early, a reasoning answer that never wrote content is billed for the
// reasoning it generated, whether its usage arrived (finish=length) or it was cut off
// before any.
func TestReasoningOnlyAnswersAreBilledWhateverEndedThem(t *testing.T) {
	reasoning := strings.Repeat("r", 40_000)
	frame := func(delta, extra string) string {
		return `data: {"id":"x","model":"m","choices":[{"index":0,"delta":{` + delta + `}` + extra + `}]` + "}\n\n"
	}
	cut := frame(`"reasoning_content":"`+reasoning+`"`, "")
	length := cut + frame(``, `,"finish_reason":"length"`) +
		"data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":8000,\"completion_tokens_details\":{\"reasoning_tokens\":8000}},\"choices\":[]}\n\n" +
		"data: [DONE]\n\n"
	for name, tc := range map[string]struct {
		body string
		want int
	}{"cut off, no usage": {cut, 10_000}, "finish=length with usage": {length, 8000}} {
		var out bytes.Buffer
		tk, _, _, _ := relayZenStream(bufio.NewWriter(&out), strings.NewReader(tc.body), nil, nil)
		if tk.completion < tc.want {
			t.Errorf("relayed %s: billed %d completion tokens, want at least %d", name, tk.completion, tc.want)
		}
		out.Reset()
		tk, _, _, _ = assembleZenStream(bufio.NewWriter(&out), io.NopCloser(strings.NewReader(tc.body)), nil, time.Hour, nil, nil)
		if tk.completion < tc.want {
			t.Errorf("assembled %s: billed %d completion tokens, want at least %d", name, tk.completion, tc.want)
		}
	}
}

// An assembled answer whose vendor failed after the answer was opened is the error
// object, not an empty answer and not a bill.
func TestAnAssembledAnswerOpenedEarlyReportsTheVendorsFailure(t *testing.T) {
	fastBeats(t)
	got, _ := early(late(&http.Response{StatusCode: 503, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"overloaded","type":"upstream_error"}}`))}, nil))
	var out bytes.Buffer
	tk, _, _, _ := assembleZenStream(bufio.NewWriter(&out), got.Body, nil, 10*time.Millisecond, nil, nil)
	if !strings.Contains(out.String(), `"error"`) || !strings.Contains(out.String(), "overloaded") {
		t.Fatalf("answer %q, want the vendor's error", out.String())
	}
	if tk.completion != 0 || tk.reasoning != 0 {
		t.Fatalf("an answer that generated nothing carries tokens %+v", tk)
	}
}

func TestASettlementOutlivesItsRequest(t *testing.T) {
	parent, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "v"))
	cancel()
	c := outlives(parent)
	if c.Err() != nil || c.Done() != nil || c.Value(ctxKey{}) != "v" {
		t.Fatalf("settlement context err=%v done=%v value=%v, want live and carrying the request's values", c.Err(), c.Done(), c.Value(ctxKey{}))
	}
}

type ctxKey struct{}
