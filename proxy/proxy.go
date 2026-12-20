// Copyright 2023-2025 Hanzo AI Inc. All Rights Reserved.
// Portions Copyright 2023 The OpenAgent Authors. All Rights Reserved.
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

package proxy

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/net/proxy"
	"hanzo.ai/ai/conf"
	"hanzo.ai/ai/log"
)

var (
	DefaultHttpClient *http.Client
	ProxyHttpClient   *http.Client
)

func InitHttpClient() {
	// not use proxy
	DefaultHttpClient = http.DefaultClient

	// use proxy
	ProxyHttpClient = getProxyHttpClient()
}

func isAddressOpen(address string) bool {
	timeout := time.Millisecond * 100
	conn, err := net.DialTimeout("tcp", address, timeout)
	if err != nil {
		// cannot connect to address, proxy is not active
		return false
	}

	if conn != nil {
		defer conn.Close()
		log.Info("Socks5 proxy enabled: %s", address)
		return true
	}

	return false
}

func getProxyHttpClient() *http.Client {
	socks5Proxy := conf.GetConfigString("socks5Proxy")
	if socks5Proxy == "" {
		return &http.Client{}
	}

	if !isAddressOpen(socks5Proxy) {
		return &http.Client{}
	}

	// https://stackoverflow.com/questions/33585587/creating-a-go-socks5-client
	dialer, err := proxy.SOCKS5("tcp", socks5Proxy, nil, proxy.Direct)
	if err != nil {
		panic(err)
	}

	tr := &http.Transport{Dial: dialer.Dial}
	return &http.Client{
		Transport: tr,
	}
}

// GetHttpClient answers the client a URL should be fetched with, and always
// answers one.
//
// The two package clients are filled by InitHttpClient at boot, so anything
// running before that line got nil and dereferenced it — a panic rather than a
// request. Three tests already worked around it by calling InitHttpClient
// themselves, which is the ordering problem stated out loud.
//
// The fallback is http.DefaultClient, which is what the non-proxy path resolves
// to anyway; a deployment that configured a proxy still gets it, because by then
// InitHttpClient has run.
func GetHttpClient(url string) *http.Client {
	if strings.Contains(url, "githubusercontent.com") || strings.Contains(url, "googleusercontent.com") || strings.Contains(url, "github.com") {
		if ProxyHttpClient != nil {
			return ProxyHttpClient
		}
		return http.DefaultClient
	}
	if DefaultHttpClient != nil {
		return DefaultHttpClient
	}
	return http.DefaultClient
}

// Local returns a strict TLS 1.3 verifying client for a loopback base URL, or
// nil for remote hosts so callers take the verifying default. When a local model
// server presents a private-CA certificate, operators supply its CA bundle via
// HANZO_LOCAL_CA_FILE; certificate verification is never disabled.
func Local(url string) *http.Client {
	if !loopback(url) {
		return nil
	}
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
	}
	if caFile := strings.TrimSpace(os.Getenv("HANZO_LOCAL_CA_FILE")); caFile != "" {
		if pemBytes, err := os.ReadFile(caFile); err == nil {
			pool, err := x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			pool.AppendCertsFromPEM(pemBytes)
			tlsCfg.RootCAs = pool
		}
	}
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: tlsCfg,
		},
	}
}

func loopback(raw string) bool {
	u, err := neturl.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
