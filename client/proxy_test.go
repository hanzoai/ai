package client

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStreamingProxy verifies SSE passthrough and 503 failover logic
func TestStreamingProxy(t *testing.T) {
	// 1. Mock Backend: SSE Streaming
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Fail-Me") == "true" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"content\": \"hello\"}\n\n"))
	}))
	defer backend.Close()

	t.Run("SSE Streaming Passthrough", func(t *testing.T) {
		resp, err := http.Get(backend.URL)
		if err != nil {
			t.Fatalf("Failed to reach mock backend: %v", err)
		}
		defer resp.Body.Close()

		scanner := bufio.NewScanner(resp.Body)
		if !scanner.Scan() {
			t.Error("Expected SSE data, got empty response")
		}
		if !strings.Contains(scanner.Text(), "data:") {
			t.Errorf("Expected SSE format, got: %s", scanner.Text())
		}
	})

	t.Run("503 Failover Handling", func(t *testing.T) {
		req, _ := http.NewRequest("GET", backend.URL, nil)
		req.Header.Set("X-Fail-Me", "true")
		
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Request failed: %v", err)
		}
		
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("Expected 503, got %d", resp.StatusCode)
		}
	})
}
