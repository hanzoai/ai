package model

import "net/http"

// Relay is what an SDK client that holds a provider's key sends through: next,
// held to the rule the relay holds its own requests to. The upstream package
// sets it (upstream/sdk.go); this package cannot import it.
var Relay = func(next http.RoundTripper, row, secret string) http.RoundTripper { return next }

// Outside is what an SDK that takes no transport asks before it sends a key to
// host: an error when it may not. The upstream package sets it.
var Outside = func(host string) error { return nil }

// Row is the provider row a provider was opened for, by name. Egress keeps a
// key under it, so a request that goes through egress carries it.
type Row struct{ name string }

// SetRow names the row. A provider built without one has no name.
func (r *Row) SetRow(name string) { r.name = name }

// Relayed is hc, or a client of its own when nil, sending through Relay. Its
// timeouts, redirects and cancellation are hc's.
func Relayed(hc *http.Client, row Row, secret string) *http.Client {
	c := http.Client{}
	if hc != nil {
		c = *hc
	}
	next := c.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	c.Transport = Relay(next, row.name, secret)
	return &c
}
