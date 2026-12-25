package model

import "net/http"

// Relay is what an SDK client that holds a provider's key sends through: next,
// held to the rule the relay holds its own requests to. The upstream package
// sets it (upstream/sdk.go); this package cannot import it.
var Relay = func(next http.RoundTripper, secret string) http.RoundTripper { return next }

// relayed is hc, or a client of its own when nil, sending through Relay. Its
// timeouts, redirects and cancellation are hc's.
func relayed(hc *http.Client, secret string) *http.Client {
	c := http.Client{}
	if hc != nil {
		c = *hc
	}
	next := c.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	c.Transport = Relay(next, secret)
	return &c
}
