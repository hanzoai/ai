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
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"zap-proto.io/go/transport"
)

// Egress relay headers agreed with hanzoai/egress POST /v1/relay.
const (
	HeaderEgressProvider = "X-Egress-Provider"
	HeaderEgressLabel    = "X-Egress-Label"
	HeaderEgressPath     = "X-Egress-Path"

	defaultEgressIAM      = "https://hanzo.id"
	defaultEgressAudience = "hanzo-egress"
	egressTokenMargin     = 60 * time.Second
)

// egressProviders is the closed set of third-party upstream provider types that
// hanzoai/egress holds custody for. Local, Ollama, Zen, Enso, and Hanzo
// first-party endpoints stay direct.
var egressProviders = map[string]bool{
	"openai":       true,
	"openrouter":   true,
	"anthropic":    true,
	"claude":       true,
	"nvidia":       true,
	"fireworks":    true,
	"digitalocean": true,
	"grok":         true,
	"gemini":       true,
	"deepseek":     true,
	"moonshot":     true,
	"cohere":       true,
	"jina":         true,
}

// egressPolicyRoutes maps named non-relay providers (lowercased provider.Name)
// to their declarative /v1/route/<id>/* policy route on hanzoai/egress.
// Checked before egressProviders so providers like spark-video (Type:
// DigitalOcean) route to their pinned host rather than /v1/relay.
var egressPolicyRoutes = map[string]string{
	"spark-video": "spark-video",
}

type egressClient struct {
	mu       sync.Mutex
	baseURL  *url.URL
	relayURL *url.URL
	iamURL   string
	appID    string
	appKey   string
	audience string
	enforce  bool
	static   string
	labels   map[string][]string

	token   string
	expires time.Time
	http    *http.Client
	now     func() time.Time
}

var defaultEgress = newEgressClientFromEnv()

func newEgressClientFromEnv() *egressClient {
	raw := firstEnv("HANZO_EGRESS_URL", "EGRESS_URL")
	c := &egressClient{
		iamURL:   strings.TrimRight(firstEnv("EGRESS_IAM_URL", "HANZO_IAM_URL", "IAM_ENDPOINT"), "/"),
		appID:    firstEnv("EGRESS_CLIENT_ID", "IAM_CLIENT_ID"),
		appKey:   firstEnv("EGRESS_CLIENT_SECRET", "IAM_CLIENT_SECRET"),
		audience: firstEnv("EGRESS_AUDIENCE", "HANZO_EGRESS_AUDIENCE"),
		enforce:  envBool("HANZO_EGRESS_ENFORCE", "EGRESS_ENFORCE"),
		static:   firstEnv("EGRESS_TOKEN"),
		labels:   parseEgressLabelsFromEnv(),
		http:     &http.Client{Timeout: 10 * time.Second},
		now:      time.Now,
	}
	if c.iamURL == "" {
		c.iamURL = defaultEgressIAM
	}
	if c.audience == "" {
		c.audience = defaultEgressAudience
	}
	if raw != "" {
		if b, u, err := parseEgressURLs(raw); err == nil {
			c.baseURL = b
			c.relayURL = u
		}
	}
	return c
}

// ResetEgressFromEnv reloads the process-wide egress relay settings from the
// environment. Intended for tests and dynamic re-initialization.
func ResetEgressFromEnv() {
	defaultEgress = newEgressClientFromEnv()
}

// EgressEnabled reports whether outbound third-party AI calls are configured to
// route through hanzoai/egress.
func EgressEnabled() bool {
	return defaultEgress.enabled()
}

// EgressEnforced reports whether HANZO_EGRESS_ENFORCE is enabled.
func EgressEnforced() bool {
	defaultEgress.mu.Lock()
	defer defaultEgress.mu.Unlock()
	return defaultEgress.enforce
}

// EgressURL returns the configured egress relay base URL, or "" when disabled.
func EgressURL() string {
	defaultEgress.mu.Lock()
	defer defaultEgress.mu.Unlock()
	if defaultEgress.relayURL == nil {
		return ""
	}
	return defaultEgress.relayURL.String()
}

// EgressRouteActive reports whether providerName is configured to route through
// a declarative /v1/route/<id>/* policy route on hanzoai/egress.
func EgressRouteActive(providerName string, emptySecret bool) bool {
	_, ok := defaultEgress.activeRoute(providerName, emptySecret)
	return ok
}

// EgressLabels returns the configured hanzo-egress credential labels for
// providerType from EGRESS_LABELS_<PROVIDER> (e.g. default,key-2,...), or nil
// when unset.
func EgressLabels(providerType string) []string {
	prov := normalizeEgressProvider(providerType)
	defaultEgress.mu.Lock()
	labels := defaultEgress.labels[prov]
	defaultEgress.mu.Unlock()
	if len(labels) == 0 {
		return nil
	}
	out := make([]string, len(labels))
	copy(out, labels)
	return out
}

func normalizeEgressProvider(providerType string) string {
	p := strings.ToLower(strings.TrimSpace(providerType))
	if p == "claude" {
		return "anthropic"
	}
	return p
}

func parseEgressLabelsFromEnv() map[string][]string {
	out := map[string][]string{}
	for prov := range egressProviders {
		norm := normalizeEgressProvider(prov)
		if _, seen := out[norm]; seen {
			continue
		}
		raw := strings.TrimSpace(os.Getenv("EGRESS_LABELS_" + strings.ToUpper(norm)))
		if raw == "" {
			continue
		}
		var list []string
		for _, part := range strings.Split(raw, ",") {
			l := strings.TrimSpace(part)
			if safeLabel(l) {
				list = append(list, l)
			}
		}
		if len(list) > 0 {
			out[norm] = list
		}
	}
	return out
}

func (c *egressClient) resolveLabel(providerType, label string) string {
	prov := normalizeEgressProvider(providerType)
	raw := strings.TrimSpace(label)

	c.mu.Lock()
	configured := c.labels[prov]
	c.mu.Unlock()

	if len(configured) > 0 {
		for _, cand := range configured {
			if raw == cand {
				return cand
			}
		}
		norm := canonicalSlotLabel(prov, raw)
		for _, cand := range configured {
			if norm == cand {
				return cand
			}
		}
		return configured[0]
	}

	if raw == "" || strings.EqualFold(raw, prov) || strings.EqualFold(raw, strings.TrimSpace(providerType)) {
		return "default"
	}
	return raw
}

func canonicalSlotLabel(prov, raw string) string {
	if raw == "" || strings.EqualFold(raw, prov) {
		return "default"
	}
	upper := strings.ToUpper(raw)
	prefix := strings.ToUpper(prov) + "_API_KEY"
	if upper == prefix {
		return "default"
	}
	if rest, ok := strings.CutPrefix(upper, prefix+"_"); ok && rest != "" {
		return "key-" + strings.ToLower(rest)
	}
	return raw
}

// isStrictMLDSA65Cert reports whether cert uses strict FIPS 204 ML-DSA-65 for
// both its subject public key and certificate signature (rejecting classical
// certs and non-ML-DSA-65 parameter sets such as ML-DSA-44/87).
func isStrictMLDSA65Cert(cert *x509.Certificate) bool {
	if cert == nil || cert.PublicKeyAlgorithm != x509.MLDSA || cert.SignatureAlgorithm != x509.MLDSA65 {
		return false
	}
	pub, ok := cert.PublicKey.(*mldsa.PublicKey)
	return ok && pub.Parameters() == mldsa.MLDSA65()
}

func parseStrictMLDSA65CAPool(pemBytes []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	rest := bytes.TrimSpace(pemBytes)
	count := 0
	for len(rest) > 0 {
		block, next := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("upstream: invalid PEM certificate block in CA bundle")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("upstream: parse CA cert: %w", err)
		}
		if isBannedP256PubKey(cert.PublicKey) {
			return nil, fmt.Errorf("%w: upstream: CA cert %q uses NIST P-256", ErrP256Banned, cert.Subject.CommonName)
		}
		if !isStrictMLDSA65Cert(cert) {
			return nil, fmt.Errorf("upstream: CA cert %q uses %v/%v, require strict ML-DSA-65",
				cert.Subject.CommonName, cert.PublicKeyAlgorithm, cert.SignatureAlgorithm)
		}
		pool.AddCert(cert)
		count++
		rest = bytes.TrimSpace(next)
	}
	if count == 0 {
		return nil, fmt.Errorf("upstream: parse CA: no certificates found")
	}
	return pool, nil
}

func verifyStrictMLDSA65TLSCert(pair *tls.Certificate, label string) error {
	if pair == nil || len(pair.Certificate) == 0 {
		return fmt.Errorf("upstream: empty %s certificate chain", label)
	}
	for i, der := range pair.Certificate {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("upstream: parse %s cert[%d]: %w", label, i, err)
		}
		if isBannedP256PubKey(cert.PublicKey) {
			return fmt.Errorf("%w: upstream: %s cert[%d] uses NIST P-256", ErrP256Banned, label, i)
		}
		if !isStrictMLDSA65Cert(cert) {
			return fmt.Errorf("upstream: %s cert[%d] uses %v/%v, require strict ML-DSA-65",
				label, i, cert.PublicKeyAlgorithm, cert.SignatureAlgorithm)
		}
	}
	return nil
}

func verifyStrictPurePQTLSState(st *tls.ConnectionState) error {
	if err := checkZAPTLSStateNoP256(st); err != nil {
		return fmt.Errorf("%w: %w", transport.ErrPurePQRequired, err)
	}
	if err := transport.VerifyPurePQTLSState(st); err != nil {
		return err
	}
	for i, cert := range st.PeerCertificates {
		if !isStrictMLDSA65Cert(cert) {
			return fmt.Errorf("upstream: peer cert[%d] uses %v/%v, require strict ML-DSA-65",
				i, cert.PublicKeyAlgorithm, cert.SignatureAlgorithm)
		}
	}
	return nil
}

// EgressTLSConfig returns a strict Pure-PQ TLS 1.3 client configuration
// (MLKEM1024 + FIPS 204 ML-DSA-65 only; zero hybrid X25519MLKEM768 or classical
// curves/certs) for dialing egress when EGRESS_TLS_CA (and optionally
// EGRESS_TLS_CERT / EGRESS_TLS_KEY for mTLS) are configured. Returns (nil, nil)
// when no EGRESS_TLS_* env vars are set.
func EgressTLSConfig() (*tls.Config, error) {
	caFile := firstEnv("EGRESS_TLS_CA", "HANZO_ZAP_TLS_CA")
	certFile := firstEnv("EGRESS_TLS_CERT", "HANZO_ZAP_TLS_CERT")
	keyFile := firstEnv("EGRESS_TLS_KEY", "HANZO_ZAP_TLS_KEY")
	if caFile == "" && certFile == "" && keyFile == "" {
		return nil, nil
	}
	if (certFile == "") != (keyFile == "") {
		return nil, fmt.Errorf("upstream: EGRESS_TLS_CERT and EGRESS_TLS_KEY must both be set")
	}
	cfg := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		CurvePreferences:       []tls.CurveID{tls.MLKEM1024},
		SessionTicketsDisabled: true,
		NextProtos:             nil,
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyStrictPurePQTLSState(&cs)
		},
	}
	if caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("upstream: read EGRESS_TLS_CA: %w", err)
		}
		pool, err := parseStrictMLDSA65CAPool(pemBytes)
		if err != nil {
			return nil, fmt.Errorf("upstream: parse EGRESS_TLS_CA: %w", err)
		}
		cfg.RootCAs = pool
	}
	if certFile != "" {
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("upstream: load EGRESS_TLS client keypair: %w", err)
		}
		if err := verifyStrictMLDSA65TLSCert(&pair, "EGRESS_TLS client"); err != nil {
			return nil, err
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	return transport.PurePQTLSConfig(cfg), nil
}

// EgressTransport wraps base so requests routed to the configured egress relay
// use Pure Native Zero-Copy Binary PQ ZAP (0x82/0x83/0x84 over zap+native+pq://,
// zap+pq://, zap+purepq://, zap://, zaps://, zt://) or the PQ TLS 1.3 HTTP
// transport when EGRESS_TLS_* are set, while legacy zap-http*:// fails closed
// and all other requests continue using base unchanged.
func EgressTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if _, ok := base.(*egressRoundTripper); ok {
		return base
	}
	return &egressRoundTripper{base: base}
}

// IsEgressTransport reports whether rt is wrapped with EgressTransport.
func IsEgressTransport(rt http.RoundTripper) bool {
	_, ok := rt.(*egressRoundTripper)
	return ok
}

type egressRoundTripper struct {
	base       http.RoundTripper
	once       sync.Once
	pq         http.RoundTripper
	zapOnce    sync.Once
	zap        http.RoundTripper
	ztHTTPOnce sync.Once
	ztHTTP     http.RoundTripper
}

func (e *egressRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req != nil && namedBy(req) != "" && req.Header.Get(HeaderEgressLabel) != "default" {
		return underName(req, e.hop)
	}
	return e.hop(req)
}

// hop sends req on the transport its address asks for.
func (e *egressRoundTripper) hop(req *http.Request) (*http.Response, error) {
	if req != nil && req.URL != nil && IsZapHTTPScheme(req.URL.Scheme) {
		return nil, fmt.Errorf("%w: scheme=%q", ErrZapHTTPForbidden, req.URL.Scheme)
	}
	if req != nil && req.URL != nil && IsZAPScheme(req.URL.Scheme) {
		e.zapOnce.Do(func() {
			e.zap = NewPurePQZAPTransport()
		})
		return e.zap.RoundTrip(req)
	}
	if req != nil && req.URL != nil {
		if svc, ok := ztServiceName(req.URL.Scheme, req.URL.Host); ok && svc != "" {
			e.ztHTTPOnce.Do(func() {
				var tr *http.Transport
				if bt, ok := e.base.(*http.Transport); ok && bt != nil {
					tr = bt.Clone()
				} else {
					tr = http.DefaultTransport.(*http.Transport).Clone()
				}
				tr.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
					host, _, err := net.SplitHostPort(addr)
					if err != nil {
						host = addr
					}
					name := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".zt")
					fn := registeredZTDialer()
					if fn == nil {
						return nil, fmt.Errorf("upstream: dialing %s over hanzozt requires upstream.RegisterZTDialer", addr)
					}
					return fn(ctx, name)
				}
				e.ztHTTP = tr
			})
			return e.ztHTTP.RoundTrip(req)
		}
	}
	if req != nil && (req.Header.Get(HeaderEgressProvider) != "" || (req.URL != nil && strings.HasPrefix(req.URL.Path, "/v1/route/"))) {
		e.once.Do(func() {
			if tlsCfg, err := EgressTLSConfig(); err == nil && tlsCfg != nil {
				if bt, ok := e.base.(*http.Transport); ok {
					tr := bt.Clone()
					tr.TLSClientConfig = tlsCfg
					e.pq = tr
				} else {
					tr := http.DefaultTransport.(*http.Transport).Clone()
					tr.TLSClientConfig = tlsCfg
					e.pq = tr
				}
			}
		})
		if e.pq != nil {
			return e.pq.RoundTrip(req)
		}
	}
	return e.base.RoundTrip(req)
}

func (c *egressClient) enabled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.relayURL != nil
}

func (c *egressClient) activeRoute(providerName string, emptySecret bool) (string, bool) {
	c.mu.Lock()
	base := c.baseURL
	enforce := c.enforce
	c.mu.Unlock()
	if base == nil {
		return "", false
	}
	routeID, ok := egressPolicyRoutes[strings.ToLower(strings.TrimSpace(providerName))]
	if !ok {
		return "", false
	}
	if !emptySecret && !enforce {
		return "", false
	}
	return routeID, true
}

// rewriteRoute retargets req in-place to <egress>/v1/route/<routeID><origPath>,
// preserving the original HTTP method, path, and query string, stripping vendor
// auth headers, and stamping a fresh Hanzo IAM JWT (aud=hanzo-egress).
func (c *egressClient) rewriteRoute(req *http.Request, routeID string) {
	if req == nil || req.URL == nil {
		return
	}
	c.mu.Lock()
	base := c.baseURL
	c.mu.Unlock()
	if base == nil {
		return
	}

	origPath := req.URL.Path
	if !strings.HasPrefix(origPath, "/") {
		origPath = "/" + origPath
	}
	routePrefix := strings.TrimRight(base.Path, "/") + "/v1/route/" + routeID

	target := *base
	target.Path = routePrefix + origPath
	if req.URL.RawPath != "" {
		rp := req.URL.RawPath
		if !strings.HasPrefix(rp, "/") {
			rp = "/" + rp
		}
		target.RawPath = routePrefix + rp
	} else {
		target.RawPath = ""
	}
	target.RawQuery = req.URL.RawQuery
	target.Fragment = ""

	req.URL = &target
	req.Host = target.Host
	req.Header.Del("x-api-key")
	req.Header.Del("Authorization")
	if tok, err := c.bearer(req.Context()); err == nil && tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
}

// active reports whether a request for providerType should be routed through
// egress. When egress is configured, calls with no local key (the target
// zero-plaintext-key state) or with EGRESS_ENFORCE=true route through egress
// for all custody-backed third-party providers.
func (c *egressClient) active(providerType string, emptySecret bool) bool {
	c.mu.Lock()
	relay := c.relayURL
	enforce := c.enforce
	c.mu.Unlock()
	if relay == nil {
		return false
	}
	if !egressProviders[strings.ToLower(strings.TrimSpace(providerType))] {
		return false
	}
	return emptySecret || enforce
}

// configured reports whether the deployment names providerType's labels itself.
func (c *egressClient) configured(providerType string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.labels[normalizeEgressProvider(providerType)]) > 0
}

// relays reports whether u is the relay's address.
func (c *egressClient) relays(u *url.URL) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.relayURL != nil && u != nil && u.Host == c.relayURL.Host && u.Path == c.relayURL.Path
}

// rewrite retargets req in-place to <egress>/v1/relay, preserving the original
// request path and query in X-Egress-Path, stripping any vendor auth headers,
// and stamping a fresh Hanzo IAM JWT in Authorization.
func (c *egressClient) rewrite(req *http.Request, providerType, label string) {
	if req == nil || req.URL == nil {
		return
	}
	c.mu.Lock()
	base := c.relayURL
	c.mu.Unlock()
	if base == nil {
		return
	}

	origPath := req.Header.Get(HeaderEgressPath)
	if origPath == "" {
		origPath = req.URL.RequestURI()
		if !strings.HasPrefix(origPath, "/") {
			origPath = "/" + origPath
		}
	}

	target := *base
	req.URL = &target
	req.Host = target.Host

	req.Header.Del("x-api-key")
	req.Header.Del("Authorization")
	req.Header.Set(HeaderEgressProvider, strings.TrimSpace(providerType))
	req.Header.Set(HeaderEgressPath, origPath)
	resolved := c.resolveLabel(providerType, label)
	if !c.configured(providerType) && resolved != "default" {
		// The label is the row's name, which the key may not be kept under.
		byName(req, normalizeEgressProvider(providerType)+"/"+resolved)
		if _, fell := keptAsDefault.Load(namedBy(req)); fell {
			resolved = "default"
		}
	}
	if safeLabel(resolved) {
		req.Header.Set(HeaderEgressLabel, resolved)
	} else {
		req.Header.Del(HeaderEgressLabel)
	}

	if tok, err := c.bearer(req.Context()); err == nil && tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
}

// bearer returns a cached Hanzo IAM access token scoped to c.audience via
// RFC 8707 client_credentials, refreshing before expiry.
func (c *egressClient) bearer(ctx context.Context) (string, error) {
	c.mu.Lock()
	if c.token != "" && c.now().Add(egressTokenMargin).Before(c.expires) {
		tok := c.token
		c.mu.Unlock()
		return tok, nil
	}
	iamURL, appID, appKey, aud, staticTok, hc := c.iamURL, c.appID, c.appKey, c.audience, c.static, c.http
	c.mu.Unlock()

	if appID == "" || appKey == "" {
		if staticTok != "" {
			return staticTok, nil
		}
		return "", fmt.Errorf("upstream: egress IAM credentials not configured")
	}

	form := url.Values{
		"grant_type": {"client_credentials"},
		"resource":   {aud},
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, iamURL+"/v1/iam/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(appID, appKey)

	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("upstream: iam token %s", resp.Status)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("upstream: iam token response missing access_token")
	}
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}

	c.mu.Lock()
	c.token = out.AccessToken
	c.expires = c.now().Add(ttl)
	c.mu.Unlock()
	return out.AccessToken, nil
}

func parseEgressURLs(raw string) (baseURL, relayURL *url.URL, err error) {
	s := strings.TrimSpace(raw)
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return nil, nil, fmt.Errorf("upstream: invalid egress URL %q", raw)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if IsZapHTTPScheme(u.Scheme) {
		return nil, nil, fmt.Errorf("%w: egress URL %q", ErrZapHTTPForbidden, raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" && !IsZAPScheme(u.Scheme) {
		return nil, nil, fmt.Errorf("upstream: invalid egress URL %q", raw)
	}
	u.RawQuery = ""
	u.Fragment = ""

	basePath := strings.TrimRight(u.Path, "/")
	basePath = strings.TrimSuffix(basePath, "/v1/relay")

	b := *u
	b.Path = basePath

	r := *u
	r.Path = basePath + "/v1/relay"
	return &b, &r, nil
}

func parseRelayURL(raw string) (*url.URL, error) {
	_, r, err := parseEgressURLs(raw)
	return r, err
}

func safeLabel(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case (c == '-' || c == '_') && i > 0:
		default:
			return false
		}
	}
	return true
}

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

func envBool(names ...string) bool {
	v := strings.ToLower(firstEnv(names...))
	return v == "1" || v == "true" || v == "yes"
}
