package upstream

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"

	"hanzo.ai/ai/model"
	"hanzo.ai/ai/object"
)

// ErrKeyOutside is a request refused because egress is enforced and it would
// have carried a provider's key past egress. It was not sent.
var ErrKeyOutside = errors.New("upstream: egress is enforced: a provider key may not be sent outside; the request was not made")

// vendors are the hosts egress speaks to, by the provider type it knows each as.
var vendors = map[string]string{
	"api.openai.com":                    "OpenAI",
	"openrouter.ai":                     "OpenRouter",
	"api.anthropic.com":                 "Anthropic",
	"api.x.ai":                          "Grok",
	"api.moonshot.cn":                   "Moonshot",
	"api.moonshot.ai":                   "Moonshot",
	"api.deepseek.com":                  "DeepSeek",
	"api.fireworks.ai":                  "Fireworks",
	"integrate.api.nvidia.com":          "Nvidia",
	"inference.do-ai.run":               "DigitalOcean",
	"generativelanguage.googleapis.com": "Gemini",
	"api.jina.ai":                       "Jina",
	"api.cohere.com":                    "Cohere",
}

// The SDK providers of the model package send by this rule.
func init() {
	model.Relay = func(next http.RoundTripper, secret string) http.RoundTripper {
		return &keyed{next: next, secret: secret}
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
	next   http.RoundTripper
	secret string
}

func (k *keyed) RoundTrip(req *http.Request) (*http.Response, error) {
	host := strings.ToLower(req.URL.Hostname())
	if ours(host) {
		return k.next.RoundTrip(req)
	}
	out := req.Clone(req.Context())
	if typ := vendors[host]; typ != "" && (EgressEnforced() || strings.TrimSpace(k.secret) == "" || strings.HasPrefix(k.secret, "kms://")) {
		Authorize(out, &object.Provider{Type: typ, ClientSecret: k.secret})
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
