package upstream

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
)

// noCredential is what egress answers, with 403, when it keeps no key under the
// label it was given. It has asked no vendor anything.
const noCredential = "egress: no credential"

// keptAsDefault are the rows, by provider and name, whose key egress keeps under
// "default". It lasts as long as the process.
var keptAsDefault sync.Map

type rowName struct{}

// byName marks req as sent under the row's name.
func byName(req *http.Request, row string) {
	*req = *req.WithContext(context.WithValue(req.Context(), rowName{}, row))
}

func namedBy(req *http.Request) string {
	row, _ := req.Context().Value(rowName{}).(string)
	return row
}

// underName sends req and, when egress keeps no key under the row's name, sends
// it once more under "default". No other answer is asked again.
func underName(req *http.Request, send func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	var body []byte
	if req.Body != nil && req.GetBody == nil {
		b, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		body = b
		req = req.Clone(req.Context())
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		req.Body, _ = req.GetBody()
	}
	resp, err := send(req)
	if err != nil || resp.StatusCode != http.StatusForbidden {
		return resp, err
	}
	head, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if err != nil || !strings.Contains(string(head), noCredential) {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
		return resp, nil
	}
	_ = resp.Body.Close()
	again := req.Clone(req.Context())
	if req.GetBody != nil {
		if again.Body, err = req.GetBody(); err != nil {
			return nil, err
		}
	}
	again.Header.Set(HeaderEgressLabel, "default")
	resp, err = send(again)
	if err == nil && resp.StatusCode < http.StatusBadRequest {
		keptAsDefault.Store(namedBy(req), true)
	}
	return resp, err
}
