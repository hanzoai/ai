package proxy

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestLocal_ReturnsNilForRemoteHosts(t *testing.T) {
	for _, u := range []string{
		"https://api.openai.com/v1",
		"https://localhost.evil.com/v1",
		"not a url",
		"",
	} {
		if got := Local(u); got != nil {
			t.Errorf("Local(%q) = non-nil, want nil for non-loopback host", u)
		}
	}
}

func TestLocal_EnforcesStrictTLSVerification(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Without trusting the server's CA, loopback HTTPS MUST fail closed (never InsecureSkipVerify).
	t.Setenv("HANZO_LOCAL_CA_FILE", "")
	hc := Local(srv.URL)
	if hc == nil {
		t.Fatalf("Local(%q) = nil, want client for loopback", srv.URL)
	}
	if resp, err := hc.Get(srv.URL); err == nil {
		resp.Body.Close()
		t.Fatalf("Local(%q) accepted untrusted self-signed cert; strict verification required", srv.URL)
	}

	// With the server's CA explicitly supplied via HANZO_LOCAL_CA_FILE, verification succeeds.
	caPath := filepath.Join(t.TempDir(), "local-ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caPath, pemBytes, 0o600); err != nil {
		t.Fatalf("write CA file: %v", err)
	}
	t.Setenv("HANZO_LOCAL_CA_FILE", caPath)

	hcTrusted := Local(srv.URL)
	resp, err := hcTrusted.Get(srv.URL)
	if err != nil {
		t.Fatalf("Local(%q) with HANZO_LOCAL_CA_FILE failed: %v", srv.URL, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}
