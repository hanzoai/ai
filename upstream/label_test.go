package upstream

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/ai/object"
)

// A relayed request goes under the row's name. Where egress keeps no key under
// it, it is asked once more under "default", and that row goes there from then
// on. No other answer, and nothing a vendor said, is asked again.
func TestARowWhoseKeyIsKeptAsDefault(t *testing.T) {
	var (
		mu    sync.Mutex
		asked []string
	)
	egress := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		label := r.Header.Get(HeaderEgressLabel)
		mu.Lock()
		asked = append(asked, label+" "+string(b))
		mu.Unlock()
		switch {
		case label == "kept-named":
		case label == "kept-vendor":
			http.Error(w, `{"error":"the vendor forbids it"}`, http.StatusForbidden)
		case label == "kept-limit":
			http.Error(w, `{"error":"slow down"}`, http.StatusTooManyRequests)
		case label != "default" || r.Header.Get("X-Egress-Path") == "/v1/nowhere":
			http.Error(w, `{"error":"egress: egress: no credential"}`, http.StatusForbidden)
		}
	}))
	defer egress.Close()
	// Registered first, so it runs once the variables are restored.
	t.Cleanup(ResetEgressFromEnv)
	t.Setenv("HANZO_EGRESS_URL", egress.URL)
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	t.Setenv("EGRESS_TOKEN", "egress-jwt")
	t.Setenv("EGRESS_CLIENT_ID", "")
	t.Setenv("EGRESS_CLIENT_SECRET", "")
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	t.Setenv("EGRESS_LABELS_DIGITALOCEAN", "")
	ResetEgressFromEnv()
	client := &http.Client{Transport: EgressTransport(nil)}

	send := func(row, path string) (int, []string) {
		t.Helper()
		r, err := http.NewRequest(http.MethodPost, "https://inference.do-ai.run"+path, strings.NewReader("body"))
		if err != nil {
			t.Fatal(err)
		}
		Authorize(r, &object.Provider{Name: row, Type: "DigitalOcean", ClientSecret: "key"})
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if _, err := io.ReadAll(resp.Body); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		got := asked
		asked = nil
		return resp.StatusCode, got
	}
	for _, c := range []struct {
		row, path string
		status    int
		asked     string
	}{
		{"kept-default", "/v1/chat", 200, "kept-default body,default body"},
		{"kept-default", "/v1/chat", 200, "default body"},
		{"kept-named", "/v1/chat", 200, "kept-named body"},
		{"kept-vendor", "/v1/chat", 403, "kept-vendor body"},
		{"kept-limit", "/v1/chat", 429, "kept-limit body"},
		{"kept-nowhere", "/v1/nowhere", 403, "kept-nowhere body,default body"},
		{"kept-nowhere", "/v1/nowhere", 403, "kept-nowhere body,default body"},
	} {
		status, got := send(c.row, c.path)
		if status != c.status || strings.Join(got, ",") != c.asked {
			t.Errorf("%s %s: %d after %q, want %d after %q", c.row, c.path, status, got, c.status, c.asked)
		}
	}
}
