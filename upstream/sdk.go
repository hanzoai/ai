package upstream

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"hanzo.ai/ai/model"
	"hanzo.ai/ai/object"
)

// ErrKeyOutside is a request refused because egress is enforced and it would
// have carried a provider's key past egress. It was not sent.
var ErrKeyOutside = errors.New("upstream: egress is enforced: a provider key may not be sent outside; the request was not made")

// vendors are the hosts egress relays to, by the provider type it knows each
// as. The host, not the row's type, is what decides that a request goes through
// egress: egress sends a type to its vendor's host whatever the row named.
var vendors = map[string]string{
	"api.openai.com":                    "OpenAI",
	"openrouter.ai":                     "OpenRouter",
	"api.anthropic.com":                 "Anthropic",
	"api.x.ai":                          "Grok",
	"api.moonshot.cn":                   "Moonshot",
	"api.deepseek.com":                  "DeepSeek",
	"api.fireworks.ai":                  "Fireworks",
	"integrate.api.nvidia.com":          "Nvidia",
	"inference.do-ai.run":               "DigitalOcean",
	"generativelanguage.googleapis.com": "Gemini",
	"api.jina.ai":                       "Jina",
	"api.cohere.com":                    "Cohere",
	"api.cohere.ai":                     "Cohere",
}

// The SDK providers of the model package send by this rule.
func init() {
	model.Outside = func(host string) error {
		if EgressEnforced() {
			return fmt.Errorf("%w (%s)", ErrKeyOutside, host)
		}
		return nil
	}
	model.Relay = func(next http.RoundTripper, row, secret string) http.RoundTripper {
		return &keyed{next: next, row: row, secret: secret}
	}
}

// relayTransport carries an SDK request that was retargeted to egress, as the
// relay's own clients do.
var relayTransport = EgressTransport(nil)

// keyed is the rule for a request an SDK built with a provider's key. One for a
// vendor egress speaks to is Authorized as the relay's are; under enforce, one
// that would still carry a key outside is refused. A request inside the
// deployment goes as built.
type keyed struct {
	next        http.RoundTripper
	row, secret string
}

func (k *keyed) RoundTrip(req *http.Request) (*http.Response, error) {
	host := strings.ToLower(req.URL.Hostname())
	if ours(host) {
		return k.next.RoundTrip(req)
	}
	out := req.Clone(req.Context())
	if typ := vendors[host]; typ != "" && (EgressEnforced() || strings.TrimSpace(k.secret) == "" || strings.HasPrefix(k.secret, "kms://")) {
		Authorize(out, &object.Provider{Type: typ, Name: k.row, ClientSecret: k.secret})
		if out.Header.Get(HeaderEgressProvider) != "" {
			unkey(out)
		}
	}
	if out.Header.Get(HeaderEgressProvider) != "" {
		return relayTransport.RoundTrip(out)
	}
	if EgressEnforced() && carriesKey(out) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("%w (%s)", ErrKeyOutside, host)
	}
	return k.next.RoundTrip(out)
}

// unkey takes off a request retargeted to egress the credentials Authorize's
// rewrite does not: egress applies its own.
func unkey(req *http.Request) {
	req.Header.Del("api-key")
	req.Header.Del("x-goog-api-key")
	if path := req.Header.Get(HeaderEgressPath); strings.Contains(path, "key=") {
		if u, err := url.ParseRequestURI(path); err == nil {
			q := u.Query()
			q.Del("key")
			q.Del("api_key")
			u.RawQuery = q.Encode()
			req.Header.Set(HeaderEgressPath, u.RequestURI())
		}
	}
}

// refuse makes req one that no client sends: its credential is taken off and
// its context ends with ErrKeyOutside, which is what sending it answers.
func refuse(req *http.Request) {
	host := req.URL.Hostname()
	req.Header.Del("Authorization")
	req.Header.Del("x-api-key")
	req.Header.Del("api-key")
	ctx, cancel := context.WithCancelCause(req.Context())
	cancel(fmt.Errorf("%w (%s)", ErrKeyOutside, host))
	*req = *req.WithContext(ctx)
}

// ours reports whether host is inside the deployment: this machine, a private
// address, a name only the cluster or the overlay resolves, or a Hanzo host.
func ours(host string) bool {
	if a, err := netip.ParseAddr(host); err == nil {
		return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast()
	}
	if !strings.Contains(host, ".") || host == "hanzo.ai" {
		return true
	}
	for _, s := range []string{".svc", ".local", ".internal", ".zt", ".hanzo.ai"} {
		if strings.HasSuffix(host, s) {
			return true
		}
	}
	return false
}

// carriesKey reports whether req holds a credential anywhere a vendor reads one.
func carriesKey(req *http.Request) bool {
	auth := strings.TrimSpace(req.Header.Get("Authorization"))
	if auth != "" && !strings.EqualFold(auth, "Bearer") {
		return true
	}
	for _, h := range []string{"api-key", "x-api-key", "x-goog-api-key"} {
		if strings.TrimSpace(req.Header.Get(h)) != "" {
			return true
		}
	}
	q := req.URL.Query()
	return q.Get("key") != "" || q.Get("api_key") != "" || req.URL.User != nil
}
