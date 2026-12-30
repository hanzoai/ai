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

package upstream

import (
	"context"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/ai/object"
	"zap-proto.io/go/transport"
)

func TestAuthorizeRoutesThroughEgressWithIAMJWT(t *testing.T) {
	var tokenCalls atomic.Int32
	iamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		if r.URL.Path != "/v1/iam/oauth/token" {
			t.Errorf("iam path = %q, want /v1/iam/oauth/token", r.URL.Path)
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "hanzo-cloud" || pass != "app-secret-1" {
			t.Errorf("basic auth = (%q, %q, %v)", user, pass, ok)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("resource") != "hanzo-egress" {
			t.Errorf("form = %v", r.Form)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "jwt-from-iam",
			"expires_in":   300,
		})
	}))
	defer iamSrv.Close()

	t.Setenv("HANZO_EGRESS_URL", "https://egress.internal:9654")
	t.Setenv("EGRESS_IAM_URL", iamSrv.URL)
	t.Setenv("EGRESS_CLIENT_ID", "hanzo-cloud")
	t.Setenv("EGRESS_CLIENT_SECRET", "app-secret-1")
	t.Setenv("EGRESS_AUDIENCE", "hanzo-egress")
	t.Setenv("HANZO_EGRESS_ENFORCE", "")
	ResetEgressFromEnv()
	t.Cleanup(func() { ResetEgressFromEnv() })

	if !EgressEnabled() {
		t.Fatal("EgressEnabled() = false, want true")
	}

	for _, tc := range []struct {
		name     string
		provider *object.Provider
		rawURL   string
		wantPath string
	}{
		{
			name:     "nvidia-nim",
			provider: &object.Provider{Type: "Nvidia", Name: "default"},
			rawURL:   "https://integrate.api.nvidia.com/v1/chat/completions",
			wantPath: "/v1/chat/completions",
		},
		{
			name:     "anthropic",
			provider: &object.Provider{Type: "Anthropic", Name: "default"},
			rawURL:   "https://api.anthropic.com/v1/messages",
			wantPath: "/v1/messages",
		},
		{
			name:     "openrouter",
			provider: &object.Provider{Type: "OpenRouter", Name: "primary"},
			rawURL:   "https://openrouter.ai/api/v1/chat/completions?foo=1",
			wantPath: "/api/v1/chat/completions?foo=1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, tc.rawURL, strings.NewReader(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("x-api-key", "stale-key")
			Authorize(req, tc.provider)

			if got := req.URL.String(); got != "https://egress.internal:9654/v1/relay" {
				t.Fatalf("URL = %q, want egress relay", got)
			}
			if got := req.Header.Get(HeaderEgressProvider); got != tc.provider.Type {
				t.Fatalf("%s = %q, want %q", HeaderEgressProvider, got, tc.provider.Type)
			}
			if got := req.Header.Get(HeaderEgressPath); got != tc.wantPath {
				t.Fatalf("%s = %q, want %q", HeaderEgressPath, got, tc.wantPath)
			}
			if got := req.Header.Get("Authorization"); got != "Bearer jwt-from-iam" {
				t.Fatalf("Authorization = %q, want Bearer jwt-from-iam", got)
			}
			if got := req.Header.Get("x-api-key"); got != "" {
				t.Fatalf("x-api-key leaked: %q", got)
			}
		})
	}

	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("IAM token endpoint called %d times, want 1 (cached)", got)
	}

	// Token refresh when inside margin.
	defaultEgress.mu.Lock()
	defaultEgress.expires = time.Now().Add(10 * time.Second)
	defaultEgress.mu.Unlock()
	req, _ := http.NewRequest(http.MethodPost, "https://api.openai.com/v1/chat/completions", nil)
	Authorize(req, &object.Provider{Type: "OpenAI"})
	if got := tokenCalls.Load(); got != 2 {
		t.Fatalf("IAM token endpoint called %d times after expiry margin, want 2", got)
	}

	// First-party / local providers stay direct even when egress is configured.
	localReq, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:11434/v1/chat/completions", nil)
	Authorize(localReq, &object.Provider{Type: "Local"})
	if localReq.URL.Host != "127.0.0.1:11434" {
		t.Fatalf("Local provider was diverted to %q", localReq.URL.String())
	}

	// Populated BYOK secret stays direct unless HANZO_EGRESS_ENFORCE=true.
	byokReq, _ := http.NewRequest(http.MethodPost, "https://api.openai.com/v1/chat/completions", nil)
	Authorize(byokReq, &object.Provider{Type: "OpenAI", ClientSecret: "sk-byok"})
	if byokReq.URL.Host != "api.openai.com" || byokReq.Header.Get("Authorization") != "Bearer sk-byok" {
		t.Fatalf("BYOK request altered unexpectedly: url=%q auth=%q", byokReq.URL, byokReq.Header.Get("Authorization"))
	}
}

func TestEgressTLSConfigEnforcesPQCurves(t *testing.T) {
	t.Setenv("EGRESS_TLS_CA", "")
	t.Setenv("EGRESS_TLS_CERT", "")
	t.Setenv("EGRESS_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	cfg, err := EgressTLSConfig()
	if err != nil || cfg != nil {
		t.Fatalf("unset EGRESS_TLS_* = (%v, %v), want (nil, nil)", cfg, err)
	}

	t.Setenv("EGRESS_TLS_CERT", "/nonexistent.crt")
	if _, err := EgressTLSConfig(); err == nil {
		t.Fatal("partial EGRESS_TLS_CERT without key must fail closed")
	}

	pki := makeTestEgressMLDSA65PKI(t)
	t.Setenv("EGRESS_TLS_CA", pki.caFile)
	t.Setenv("EGRESS_TLS_CERT", pki.certFile)
	t.Setenv("EGRESS_TLS_KEY", pki.keyFile)
	cfg, err = EgressTLSConfig()
	if err != nil {
		t.Fatalf("EgressTLSConfig(ML-DSA-65): %v", err)
	}
	if cfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("MinVersion = 0x%04x, want TLS 1.3", cfg.MinVersion)
	}
	if len(cfg.CurvePreferences) != 1 || cfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("CurvePreferences = %v, want [MLKEM1024] only", cfg.CurvePreferences)
	}
}

func TestAuthorizeIdempotentPathUnderEgressEnforce(t *testing.T) {
	t.Cleanup(func() { ResetEgressFromEnv() })
	t.Setenv("HANZO_EGRESS_URL", "https://egress.internal:9654")
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	t.Setenv("EGRESS_TOKEN", "test-egress-jwt")
	t.Setenv("EGRESS_CLIENT_ID", "")
	t.Setenv("EGRESS_CLIENT_SECRET", "")
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	ResetEgressFromEnv()

	if !EgressEnforced() {
		t.Fatal("EgressEnforced() = false, want true")
	}

	req, err := http.NewRequest(http.MethodPost, "https://openrouter.ai/api/v1/chat/completions", nil)
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	p := &object.Provider{Name: "openrouter", Type: "OpenRouter", ClientSecret: "sk-should-be-stripped"}
	Authorize(req, p)
	// Second Authorize (e.g. family_keys sendKeyed after zen_client) must preserve X-Egress-Path.
	Authorize(req, p)

	if got := req.Header.Get(HeaderEgressPath); got != "/api/v1/chat/completions" {
		t.Fatalf("%s = %q, want /api/v1/chat/completions", HeaderEgressPath, got)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer test-egress-jwt" {
		t.Fatalf("Authorization = %q, want Bearer test-egress-jwt", got)
	}
}

func TestEgressTransportIdempotent(t *testing.T) {
	rt := EgressTransport(nil)
	if !IsEgressTransport(rt) {
		t.Fatal("IsEgressTransport(EgressTransport(nil)) = false, want true")
	}
	if EgressTransport(rt) != rt {
		t.Fatal("EgressTransport should not double-wrap")
	}
	if IsEgressTransport(http.DefaultTransport) {
		t.Fatal("IsEgressTransport(http.DefaultTransport) = true, want false")
	}
}

func TestEgressLabelResolutionAndEnvLabels(t *testing.T) {
	t.Cleanup(func() { ResetEgressFromEnv() })
	t.Setenv("HANZO_EGRESS_URL", "http://hanzo-egress.hanzo.svc.cluster.local:8080")
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	t.Setenv("EGRESS_TOKEN", "jwt-test")
	t.Setenv("EGRESS_CLIENT_ID", "")
	t.Setenv("EGRESS_CLIENT_SECRET", "")
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	t.Setenv("EGRESS_LABELS_OPENROUTER", "default,key-2,key-3")
	ResetEgressFromEnv()

	labels := EgressLabels("OpenRouter")
	if len(labels) != 3 || labels[0] != "default" || labels[1] != "key-2" || labels[2] != "key-3" {
		t.Fatalf("EgressLabels(OpenRouter) = %v, want [default key-2 key-3]", labels)
	}

	for _, tc := range []struct {
		provName string
		want     string
	}{
		{"openrouter", "default"},
		{"OPENROUTER_API_KEY", "default"},
		{"OPENROUTER_API_KEY_2", "key-2"},
		{"key-3", "key-3"},
		{"unknown-name", "default"},
	} {
		req, _ := http.NewRequest(http.MethodPost, "https://openrouter.ai/api/v1/chat/completions", nil)
		Authorize(req, &object.Provider{Type: "OpenRouter", Name: tc.provName})
		if got := req.Header.Get(HeaderEgressLabel); got != tc.want {
			t.Errorf("provider.Name=%q -> X-Egress-Label=%q, want %q", tc.provName, got, tc.want)
		}
	}
}

type testEgressPQPKI struct {
	caFile    string
	certFile  string
	keyFile   string
	serverTLS *tls.Config
}

func makeTestEgressMLDSA65PKI(t *testing.T) testEgressPQPKI {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-egress-test-mldsa65-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(CA): %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("ParseCertificate(CA): %v", err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	caFile := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	signLeaf := func(serial int64, cn string, extUsage x509.ExtKeyUsage) (tls.Certificate, []byte, []byte) {
		leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa.GenerateKey(%s): %v", cn, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{extUsage},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, leafKey.Public(), caKey)
		if err != nil {
			t.Fatalf("CreateCertificate(%s): %v", cn, err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
		if err != nil {
			t.Fatalf("MarshalPKCS8PrivateKey(%s): %v", cn, err)
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatalf("ParseCertificate(%s): %v", cn, err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: leafKey, Leaf: leaf},
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	}

	serverCert, _, _ := signLeaf(2, "hanzo-egress-test", x509.ExtKeyUsageServerAuth)
	_, clientCertPEM, clientKeyPEM := signLeaf(3, "hanzo-ai-test", x509.ExtKeyUsageClientAuth)

	certFile := filepath.Join(dir, "tls.crt")
	keyFile := filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certFile, clientCertPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, clientKeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	serverTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	return testEgressPQPKI{caFile: caFile, certFile: certFile, keyFile: keyFile, serverTLS: serverTLS}
}

func TestAuthorizeAndTransportPurePQZAPEgress(t *testing.T) {
	pki := makeTestEgressMLDSA65PKI(t)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := tls.NewListener(rawLn, pki.serverTLS)
	headerVal := func(hdrs []HeaderPair, name string) string {
		for _, kv := range hdrs {
			if strings.EqualFold(kv.Key, name) {
				return kv.Value
			}
		}
		return ""
	}
	serveNativePQZAPConn(ln, func(req OpRequest, writeResp func(OpResponse) error, writeFrame func(StreamFrame) error) error {
		if req.OpID != "POST /v1/relay" {
			return writeResp(OpResponse{Status: http.StatusNotFound})
		}
		if got := headerVal(req.Headers, "Authorization"); got != "Bearer pq-zap-jwt" {
			return writeResp(OpResponse{Status: http.StatusUnauthorized})
		}
		if got := headerVal(req.Headers, HeaderEgressProvider); got != "OpenRouter" {
			return writeResp(OpResponse{Status: http.StatusBadRequest})
		}
		if got := headerVal(req.Headers, HeaderEgressLabel); got != "key-2" {
			return writeResp(OpResponse{Status: http.StatusBadRequest})
		}
		if got := headerVal(req.Headers, HeaderEgressPath); got != "/api/v1/chat/completions" {
			return writeResp(OpResponse{Status: http.StatusBadRequest})
		}
		if strings.Contains(string(req.Payload), `"stream":true`) {
			if err := writeResp(OpResponse{
				Status:    http.StatusOK,
				EdgeFlags: EdgeFlagStreaming,
				Headers:   []HeaderPair{{Key: "Content-Type", Value: "text/event-stream"}},
			}); err != nil {
				return err
			}
			if err := writeFrame(StreamFrame{
				StreamID: req.StreamID,
				Seq:      1,
				Flags:    StreamFlagData,
				Data:     []byte("data: {\"choices\":[{\"delta\":{\"content\":\"pq-ok\"}}]}\n\n"),
			}); err != nil {
				return err
			}
			return writeFrame(StreamFrame{
				StreamID: req.StreamID,
				Seq:      2,
				Flags:    StreamFlagData | StreamFlagEnd,
				Data:     []byte("data: [DONE]\n\n"),
			})
		}
		return writeResp(OpResponse{
			Status:  http.StatusOK,
			Headers: []HeaderPair{{Key: "Content-Type", Value: "application/json"}},
			Payload: []byte(`{"id":"cmpl-pq","choices":[{"message":{"content":"ok"}}]}`),
		})
	})
	defer func() {
		_ = ln.Close()
	}()

	addr := rawLn.Addr().String()
	t.Cleanup(func() { ResetEgressFromEnv() })
	t.Setenv("HANZO_EGRESS_URL", "zap+pq://"+addr)
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	t.Setenv("EGRESS_TOKEN", "pq-zap-jwt")
	t.Setenv("EGRESS_CLIENT_ID", "")
	t.Setenv("EGRESS_CLIENT_SECRET", "")
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	t.Setenv("EGRESS_TLS_CERT", "")
	t.Setenv("EGRESS_TLS_KEY", "")
	t.Setenv("EGRESS_TLS_CA", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", pki.certFile)
	t.Setenv("HANZO_ZAP_TLS_KEY", pki.keyFile)
	t.Setenv("HANZO_ZAP_TLS_CA", pki.caFile)
	t.Setenv("EGRESS_LABELS_OPENROUTER", "default,key-2")
	ResetEgressFromEnv()

	if got := EgressURL(); got != "zap+pq://"+addr+"/v1/relay" {
		t.Fatalf("EgressURL() = %q, want zap+pq://%s/v1/relay", got, addr)
	}

	client := &http.Client{Transport: EgressTransport(nil)}
	prov := &object.Provider{Type: "OpenRouter", Name: "OPENROUTER_API_KEY_2"}

	// 1. Buffered JSON completion over Pure-PQ mTLS 1.3 ZAP.
	req, err := http.NewRequest(http.MethodPost, "https://openrouter.ai/api/v1/chat/completions", strings.NewReader(`{"model":"zen-4","stream":false}`))
	if err != nil {
		t.Fatal(err)
	}
	Authorize(req, prov)
	if req.URL.Scheme != "zap+pq" || req.URL.Host != addr || req.URL.Path != "/v1/relay" {
		t.Fatalf("rewritten URL = %q, want zap+pq://%s/v1/relay", req.URL.String(), addr)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("buffered zap+pq request failed: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"cmpl-pq"`) {
		t.Fatalf("buffered zap+pq response = %d %s", resp.StatusCode, body)
	}

	// 2. Streaming SSE completion over Pure-PQ mTLS 1.3 ZAP.
	sreq, err := http.NewRequest(http.MethodPost, "https://openrouter.ai/api/v1/chat/completions", strings.NewReader(`{"model":"zen-4","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	Authorize(sreq, prov)
	sresp, err := client.Do(sreq)
	if err != nil {
		t.Fatalf("streaming zap+pq request failed: %v", err)
	}
	streamBody, err := io.ReadAll(sresp.Body)
	_ = sresp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if sresp.StatusCode != http.StatusOK || !strings.HasPrefix(sresp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream zap+pq status=%d ct=%q", sresp.StatusCode, sresp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(streamBody), `"pq-ok"`) || !strings.Contains(string(streamBody), `[DONE]`) {
		t.Fatalf("stream zap+pq body = %q, missing chunks", string(streamBody))
	}

	// 3. Rejects classical Ed25519 server certs (fail-closed Pure-PQ verification).
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(9),
		Subject:               pkix.Name{CommonName: "classical-egress"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	cDER, err := x509.CreateCertificate(rand.Reader, cTmpl, cTmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	cRawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cLn := tls.NewListener(cRawLn, &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{cDER}, PrivateKey: priv}},
	})
	serveNativePQZAPConn(cLn, func(req OpRequest, writeResp func(OpResponse) error, _ func(StreamFrame) error) error {
		return writeResp(OpResponse{Status: http.StatusOK})
	})
	defer func() {
		_ = cLn.Close()
	}()

	badReq, _ := http.NewRequest(http.MethodPost, "zap+pq://"+cRawLn.Addr().String()+"/v1/relay", strings.NewReader(`{}`))
	if _, err := client.Do(badReq); err == nil {
		t.Fatal("Pure-PQ ZAP egress transport unexpectedly accepted classical Ed25519 server")
	}

	// 4. Fail-closed when PQ certs are unset.
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	noCertClient := &http.Client{Transport: EgressTransport(nil)}
	noCertReq, _ := http.NewRequest(http.MethodPost, "zap+pq://"+addr+"/v1/relay", strings.NewReader(`{}`))
	if _, err := noCertClient.Do(noCertReq); err == nil {
		t.Fatal("Pure-PQ ZAP egress transport succeeded without client certs")
	}
}

func TestAuthorizeSparkVideoRoutesViaPolicyRoute(t *testing.T) {
	t.Cleanup(func() { ResetEgressFromEnv() })

	// 1. Backwards compatibility: HANZO_EGRESS_URL unset stays direct with raw bearer.
	t.Setenv("HANZO_EGRESS_URL", "")
	t.Setenv("EGRESS_URL", "")
	t.Setenv("HANZO_EGRESS_ENFORCE", "")
	ResetEgressFromEnv()

	prov := &object.Provider{
		Name:         "spark-video",
		Type:         "DigitalOcean",
		ProviderUrl:  "https://spark-video.hanzo.ai/v1",
		ClientSecret: "raw-spark-key",
	}
	directReq, _ := http.NewRequest(http.MethodPost, "https://spark-video.hanzo.ai/v1/videos", nil)
	Authorize(directReq, prov)
	if directReq.URL.String() != "https://spark-video.hanzo.ai/v1/videos" {
		t.Fatalf("direct URL = %q, want original", directReq.URL.String())
	}
	if got := directReq.Header.Get("Authorization"); got != "Bearer raw-spark-key" {
		t.Fatalf("direct Authorization = %q, want Bearer raw-spark-key", got)
	}

	// 2. HANZO_EGRESS_URL set (zap+pq://) + empty/kms secret routes via /v1/route/spark-video/*
	//    (NOT /v1/relay DigitalOcean), preserving method, path, and query.
	t.Setenv("HANZO_EGRESS_URL", "zap+pq://hanzo-egress.hanzo.svc.cluster.local:9653")
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	t.Setenv("EGRESS_TOKEN", "egress-jwt-spark-video")
	t.Setenv("EGRESS_CLIENT_ID", "")
	t.Setenv("EGRESS_CLIENT_SECRET", "")
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	ResetEgressFromEnv()

	if !EgressRouteActive("spark-video", true) {
		t.Fatal("EgressRouteActive(spark-video, true) = false, want true")
	}

	for _, tc := range []struct {
		method  string
		rawURL  string
		wantURL string
		secret  string
	}{
		{
			method:  http.MethodPost,
			rawURL:  "https://spark-video.hanzo.ai/v1/videos",
			wantURL: "zap+pq://hanzo-egress.hanzo.svc.cluster.local:9653/v1/route/spark-video/v1/videos",
			secret:  "",
		},
		{
			method:  http.MethodGet,
			rawURL:  "https://spark-video.hanzo.ai/v1/videos/vid_42",
			wantURL: "zap+pq://hanzo-egress.hanzo.svc.cluster.local:9653/v1/route/spark-video/v1/videos/vid_42",
			secret:  "kms://SPARK_VIDEO_API_KEY",
		},
		{
			method:  http.MethodGet,
			rawURL:  "https://spark-video.hanzo.ai/v1/videos/vid_42/content?variant=mp4",
			wantURL: "zap+pq://hanzo-egress.hanzo.svc.cluster.local:9653/v1/route/spark-video/v1/videos/vid_42/content?variant=mp4",
			secret:  "legacy-key-stripped-by-enforce",
		},
	} {
		p := &object.Provider{Name: "spark-video", Type: "DigitalOcean", ClientSecret: tc.secret}
		req, _ := http.NewRequest(tc.method, tc.rawURL, nil)
		Authorize(req, p)
		if req.URL.String() != tc.wantURL {
			t.Errorf("%s %s -> URL=%q, want %q", tc.method, tc.rawURL, req.URL.String(), tc.wantURL)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer egress-jwt-spark-video" {
			t.Errorf("%s %s -> Authorization=%q, want Bearer egress-jwt-spark-video", tc.method, tc.rawURL, got)
		}
		if got := req.Header.Get(HeaderEgressProvider); got != "" {
			t.Errorf("%s %s -> unexpected %s=%q on policy route", tc.method, tc.rawURL, HeaderEgressProvider, got)
		}
	}
}

func TestZTEgressServiceParsingAndPurePQDial(t *testing.T) {
	cases := []struct {
		scheme  string
		host    string
		wantSvc string
		wantZT  bool
	}{
		{"zt", "egress", "egress", true},
		{"zt", "egress.zt", "egress", true},
		{"zap+pq+zt", "egress", "egress", true},
		{"zap+purepq+zt", "egress", "egress", true},
		{"zap+native+pq+zt", "egress", "egress", true},
		{"zap+zt", "zen", "zen", true},
		{"zap+pq", "egress.zt", "egress", true},
		{"zap+pq", "egress.zt:9653", "egress", true},
		{"zap+native+pq", "egress.zt:9653", "egress", true},
		{"zap+pq", "hanzo-egress.hanzo.svc.cluster.local:9653", "", false},
		{"https", "api.hanzo.ai", "", false},
	}
	for _, tc := range cases {
		got, ok := ztServiceName(tc.scheme, tc.host)
		if ok != tc.wantZT || got != tc.wantSvc {
			t.Errorf("ztServiceName(%q, %q) = (%q, %v), want (%q, %v)", tc.scheme, tc.host, got, ok, tc.wantSvc, tc.wantZT)
		}
	}

	// Build an ML-DSA-65 mesh PKI matching Secret/hanzo-pq-zap-tls (CN=hanzo-pq-zap.internal).
	dir := t.TempDir()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-pq-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)
	caFile := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: meshInternalSNI},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{meshInternalSNI, "s3", "cloud"},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKeyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	leafParsed, err := x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatal(err)
	}
	meshCert := tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey, Leaf: leafParsed}
	certFile := filepath.Join(dir, "tls.crt")
	keyFile := filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: leafKeyDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	serverTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{meshCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := tls.NewListener(rawLn, serverTLS)
	serveNativePQZAPConn(ln, func(req OpRequest, writeResp func(OpResponse) error, _ func(StreamFrame) error) error {
		return writeResp(OpResponse{
			Status:  http.StatusOK,
			Headers: []HeaderPair{{Key: "Content-Type", Value: "application/json"}},
			Payload: []byte(`{"id":"zt-egress-ok"}`),
		})
	})
	defer func() {
		_ = ln.Close()
	}()

	t.Cleanup(func() {
		RegisterZTDialer(nil)
		ResetEgressFromEnv()
	})
	t.Setenv("HANZO_EGRESS_URL", "zt://egress")
	t.Setenv("HANZO_EGRESS_ENFORCE", "true")
	t.Setenv("EGRESS_TOKEN", "zt-jwt")
	t.Setenv("EGRESS_CLIENT_ID", "")
	t.Setenv("EGRESS_CLIENT_SECRET", "")
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	t.Setenv("EGRESS_TLS_CERT", "")
	t.Setenv("EGRESS_TLS_KEY", "")
	t.Setenv("EGRESS_TLS_CA", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("HANZO_PQ_TLS_DIR", dir)
	ResetEgressFromEnv()

	if !EgressEnabled() || EgressURL() != "zt://egress/v1/relay" {
		t.Fatalf("EgressEnabled=%v EgressURL=%q, want true / zt://egress/v1/relay", EgressEnabled(), EgressURL())
	}

	// 1. Fails closed when no ZT dialer is registered.
	RegisterZTDialer(nil)
	prov := &object.Provider{Type: "OpenRouter", Name: "OPENROUTER_API_KEY"}
	client := &http.Client{Transport: EgressTransport(nil)}
	req0, _ := http.NewRequest(http.MethodPost, "https://openrouter.ai/api/v1/chat/completions", strings.NewReader(`{}`))
	Authorize(req0, prov)
	if _, err := client.Do(req0); err == nil {
		t.Fatal("zt://egress succeeded without a registered ZT dialer")
	}

	// 2. Dials logical service "egress" via registered ZT dialer + Pure-PQ mTLS (mesh SNI).
	var mu sync.Mutex
	var dialedServices []string
	RegisterZTDialer(func(ctx context.Context, service string) (net.Conn, error) {
		mu.Lock()
		dialedServices = append(dialedServices, service)
		mu.Unlock()
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", rawLn.Addr().String())
	})

	req, _ := http.NewRequest(http.MethodPost, "https://openrouter.ai/api/v1/chat/completions", strings.NewReader(`{"model":"zen-4"}`))
	Authorize(req, prov)
	if req.URL.String() != "zt://egress/v1/relay" {
		t.Fatalf("rewritten URL = %q, want zt://egress/v1/relay", req.URL.String())
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("zt://egress request failed: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"zt-egress-ok"`) {
		t.Fatalf("zt://egress response = %d %s", resp.StatusCode, body)
	}
	mu.Lock()
	gotDialed := append([]string(nil), dialedServices...)
	mu.Unlock()
	if len(gotDialed) != 1 || gotDialed[0] != "egress" {
		t.Fatalf("ZT dialer called with %v, want [egress]", gotDialed)
	}
}
