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
	"strings"
	"sync"
	"time"

	"hanzo.ai/authz/edge"
)

// The published JWKS (served at <endpoint>/v1/iam/.well-known/jwks, HIP-0111) is the
// one source of the IAM signing keys. A token is verified against it, keyed by the
// token's `kid`. The keys are ML-DSA-65 AKP entries, read by authz's edge cache, the
// same one every other verifier of IAM's tokens reads.

const jwksTTL = 10 * time.Minute

// keys holds one edge.Keys per JWKS URL.
var keys sync.Map

// keysFor returns the cache for an endpoint's JWKS.
func keysFor(endpoint string) *edge.Keys {
	url := jwksURL(endpoint)
	if k, ok := keys.Load(url); ok {
		return k.(*edge.Keys)
	}
	k, _ := keys.LoadOrStore(url, edge.NewKeys(url, jwksTTL))
	return k.(*edge.Keys)
}

// ForgetJWKSCache drops the cached key set for one endpoint. The cache is keyed
// by URL, and a URL says nothing about whether the server behind it still signs
// with the same key: an httptest server hands its port to the next one as soon
// as it closes, so a suite that mints a fresh key per test can verify a new
// token against a dead test's keys and report a bad signature.
func ForgetJWKSCache(endpoint string) { keys.Delete(jwksURL(endpoint)) }

// jwksURL derives the JWKS endpoint from an IAM base URL.
func jwksURL(endpoint string) string {
	return strings.TrimRight(endpoint, "/") + "/v1/iam/.well-known/jwks"
}
