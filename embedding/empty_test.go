package embedding

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/ai/model"
)

type answering string

func (a answering) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Request: r, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(a)))}, nil
}

// A vendor's 200 that holds no embedding, or half of one, is its failure by
// name, never a panic and never a result to charge for.
func TestAnAnswerWithoutAnEmbeddingIsTheVendorsFailure(t *testing.T) {
	was := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = was })
	for _, u := range []model.Upstream{model.OpenAI, model.Cohere, model.Gemini, model.Jina, model.MiniMax} {
		for _, body := range []string{`{}`, `{"data":[]}`, `{"data":[{}]}`, `{"embeddings":{}}`, `{"response_type":"embeddings_floats","embeddings":[]}`} {
			http.DefaultTransport = answering(body)
			p, err := Open(Spec{Upstream: u, Model: "m", Secret: "key", URL: "https://vendor.example/v1/embeddings", Lang: "en"})
			if err != nil || p == nil {
				t.Fatalf("%s: no provider: %v", u, err)
			}
			vector, result, err := p.QueryVector("hi", context.Background(), "en")
			if err == nil || vector != nil || result != nil {
				t.Errorf("%s answered %s: vector %v result %v err %v", u, body, vector, result, err)
			} else if u == model.OpenAI && !errors.Is(err, ErrNoEmbedding) {
				t.Errorf("%s answered %s: %v, want ErrNoEmbedding", u, body, err)
			}
		}
	}
}
