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

package iam

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// JWKS-based token verification. The published JWKS (served at
// <endpoint>/v1/iam/.well-known/jwks, HIP-0111) is the canonical, public source
// of the IAM signing keys. Verify against it, keyed by the token's `kid`. This
// is proper OIDC and independent of how a cert was configured.

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

type jwksDoc struct {
	Keys []jwk `json:"keys"`
}

type jwksCacheEntry struct {
	keys      map[string]crypto.PublicKey
	fetchedAt time.Time
}

var (
	jwksCache   = map[string]jwksCacheEntry{}
	jwksCacheMu sync.RWMutex
)

const jwksTTL = 10 * time.Minute

// ForgetJWKSCache drops the cached key set for one endpoint. The cache is keyed
// by URL, and a URL says nothing about whether the server behind it still signs
// with the same key: an httptest server hands its port to the next one as soon
// as it closes, so a suite that mints a fresh key per test can verify a new
// token against a dead test's keys and report "crypto/rsa: verification error".
func ForgetJWKSCache(endpoint string) {
	jwksCacheMu.Lock()
	delete(jwksCache, jwksURL(endpoint))
	jwksCacheMu.Unlock()
}

// jwksURL derives the JWKS endpoint from an IAM base URL.
func jwksURL(endpoint string) string {
	return strings.TrimRight(endpoint, "/") + "/v1/iam/.well-known/jwks"
}

// jwkToMLDSA65PublicKey reconstructs a FIPS 204 ML-DSA-65 public key from a
// JWK's base64url x parameter (1,952 raw bytes).
func jwkToMLDSA65PublicKey(k jwk) (*mldsa.PublicKey, error) {
	raw, err := base64.RawURLEncoding.DecodeString(k.X)
	if err != nil {
		return nil, fmt.Errorf("iam: jwk mldsa x decode: %w", err)
	}
	pk, err := mldsa.NewPublicKey(mldsa.MLDSA65(), raw)
	if err != nil {
		return nil, fmt.Errorf("iam: jwk mldsa65 public key: %w", err)
	}
	return pk, nil
}

// jwkToRSAPublicKey reconstructs an RSA public key from a JWK's base64url n/e.
func jwkToRSAPublicKey(k jwk) (*rsa.PublicKey, error) {
	nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
	if err != nil {
		return nil, fmt.Errorf("iam: jwk n decode: %w", err)
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
	if err != nil {
		return nil, fmt.Errorf("iam: jwk e decode: %w", err)
	}
	e := 0
	for _, b := range eBytes {
		e = e<<8 | int(b)
	}
	if e == 0 {
		e = 65537
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: e}, nil
}

func jwkToECPublicKey(k jwk) (*ecdsa.PublicKey, error) {
	var curve elliptic.Curve
	switch k.Crv {
	case "P-256":
		curve = elliptic.P256()
	case "P-384":
		curve = elliptic.P384()
	case "P-521":
		curve = elliptic.P521()
	default:
		return nil, fmt.Errorf("iam: unsupported jwk ec curve %q", k.Crv)
	}
	xb, err := base64.RawURLEncoding.DecodeString(k.X)
	if err != nil {
		return nil, fmt.Errorf("iam: jwk ec x decode: %w", err)
	}
	yb, err := base64.RawURLEncoding.DecodeString(k.Y)
	if err != nil {
		return nil, fmt.Errorf("iam: jwk ec y decode: %w", err)
	}
	x := new(big.Int).SetBytes(xb)
	y := new(big.Int).SetBytes(yb)
	if !curve.IsOnCurve(x, y) {
		return nil, fmt.Errorf("iam: jwk ec point not on curve %s", k.Crv)
	}
	return &ecdsa.PublicKey{Curve: curve, X: x, Y: y}, nil
}

func jwkToPublicKey(k jwk) (crypto.PublicKey, error) {
	switch strings.ToUpper(strings.TrimSpace(k.Kty)) {
	case "MLDSA":
		return jwkToMLDSA65PublicKey(k)
	case "RSA":
		return jwkToRSAPublicKey(k)
	case "EC":
		return jwkToECPublicKey(k)
	default:
		return nil, fmt.Errorf("iam: unsupported jwk kty %q", k.Kty)
	}
}

// fetchJWKS loads (and caches) the signing keys for an endpoint, keyed by kid.
// When forceRefresh is true, any cached entry is bypassed so a newly rotated
// signing key (e.g. cert-hanzo-mldsa65) is picked up immediately.
func fetchJWKS(endpoint string, forceRefresh bool) (map[string]crypto.PublicKey, error) {
	url := jwksURL(endpoint)

	if !forceRefresh {
		jwksCacheMu.RLock()
		if ce, ok := jwksCache[url]; ok && time.Since(ce.fetchedAt) < jwksTTL {
			jwksCacheMu.RUnlock()
			return ce.keys, nil
		}
		jwksCacheMu.RUnlock()
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("iam: fetch jwks: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("iam: fetch jwks: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("iam: read jwks: %w", err)
	}
	var doc jwksDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("iam: parse jwks: %w", err)
	}
	keys := map[string]crypto.PublicKey{}
	for _, k := range doc.Keys {
		pk, err := jwkToPublicKey(k)
		if err != nil {
			continue
		}
		keys[k.Kid] = pk
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("iam: jwks had no usable signing keys")
	}

	jwksCacheMu.Lock()
	jwksCache[url] = jwksCacheEntry{keys: keys, fetchedAt: time.Now()}
	jwksCacheMu.Unlock()
	return keys, nil
}

// jwksPublicKey returns the public key for a token's kid from the endpoint's
// JWKS. When kid is empty and exactly one key exists, that key is returned.
// On a kid cache miss, the JWKS is refreshed once before failing closed.
func jwksPublicKey(endpoint, kid string) (crypto.PublicKey, error) {
	keys, err := fetchJWKS(endpoint, false)
	if err != nil {
		return nil, err
	}
	if kid != "" {
		if pk, ok := keys[kid]; ok {
			return pk, nil
		}
		// Refresh once on unknown kid so newly rotated MLDSA65 keys verify immediately.
		if fresh, ferr := fetchJWKS(endpoint, true); ferr == nil {
			if pk, ok := fresh[kid]; ok {
				return pk, nil
			}
		}
		return nil, fmt.Errorf("iam: no jwks key for kid %q", kid)
	}
	if len(keys) == 1 {
		for _, pk := range keys {
			return pk, nil
		}
	}
	return nil, fmt.Errorf("iam: kid required (jwks has %d keys)", len(keys))
}
