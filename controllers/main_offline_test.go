package controllers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
)

// offline keeps this package's tests on this machine: the default transport
// dials loopback only, and no name is looked up, so no client a test builds
// reaches a vendor.
func offline() {
	t := http.DefaultTransport.(*http.Transport)
	t.Proxy = nil
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if ip := net.ParseIP(host); err != nil || (host != "localhost" && (ip == nil || !ip.IsLoopback())) {
			return nil, fmt.Errorf("test: nothing outside this machine is reached: %s", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("test: no name service")
	}}
}
