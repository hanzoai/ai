package model

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hanzoai/go-openai"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// openRouterAnswers makes OpenRouter answer every call with status and body, and
// returns the last request body and URL it was sent.
func openRouterAnswers(t *testing.T, status int, kind, body string) (sent, url *string) {
	t.Helper()
	sent, url = new(string), new(string)
	was := http.DefaultTransport
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if !strings.HasPrefix(r.URL.String(), openRouterURL) {
			return was.RoundTrip(r)
		}
		var b []byte
		if r.Body != nil {
			b, _ = io.ReadAll(r.Body)
		}
		*sent, *url = string(b), r.URL.String()
		return &http.Response{
			StatusCode: status, Request: r,
			Header: http.Header{"Content-Type": {kind}},
			Body:   io.NopCloser(strings.NewReader(body)),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = was })
	return sent, url
}

func askOpenRouter(t *testing.T, id string) (string, error) {
	t.Helper()
	p, err := Open(Spec{Upstream: OpenRouter, Model: id, Secret: "key"})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	_, err = p.QueryText("Say hi", w, nil, "", nil, nil, "en")
	return w.Body.String(), err
}

// Any id OpenRouter serves is sent to it, under that id.
func TestOpenRouterIsSentTheModelAsked(t *testing.T) {
	for _, id := range []string{"minimax/minimax-m3.1-flash", "deepseek/deepseek-v4.1-flash-1017"} {
		sent, url := openRouterAnswers(t, 200, "text/event-stream",
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		out, err := askOpenRouter(t, id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if !strings.Contains(out, "hello") {
			t.Errorf("%s: answer not written: %q", id, out)
		}
		if *url != openRouterURL+"/chat/completions" || !strings.Contains(*sent, `"model":"`+id+`"`) {
			t.Errorf("%s: sent %s to %s", id, *sent, *url)
		}
	}
}

// A refusal keeps its status, which is what the failover reads to tell an empty
// account from a bad request.
func TestOpenRouterRefusalKeepsItsStatus(t *testing.T) {
	openRouterAnswers(t, 402, "application/json", `{"error":{"message":"Insufficient credits","code":402}}`)
	_, err := askOpenRouter(t, "minimax/minimax-m3")
	var api *openai.APIError
	if !errors.As(err, &api) || api.HTTPStatusCode != 402 {
		t.Fatalf("want a 402 APIError, got %T %v", err, err)
	}
}
