// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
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

// Package authtest mints a credential a test can present.
//
// Identity here is a VERIFIED token and nothing else. GetSessionClaims parses and
// validates; there is no field to write a principal into and no store to seed. That
// is the property worth keeping — it is what stopped this service minting its own
// admins out of an MD5 and a memory map — so a test that needs an authenticated
// caller has to present a real credential rather than fabricate the answer.
//
// So this signs one. It stands up an IAM that publishes an ML-DSA-65 key, points the
// verifier at it, and signs against the matching private key, and the code under
// test then authenticates exactly the way it does in production: the same parse, the
// same signature check against a published key named by the token's kid, the same
// issuer policy. Nothing is bypassed and no seam is added to reach around.
//
// A test that fabricates an identity is not testing authorisation — it is testing
// an entry point of its own. This is the entry point everyone else uses.
//
// The key is generated once per process and never leaves it, so a token minted here
// is worth nothing anywhere else. It lives under internal/ and only tests import it.
package authtest

import (
	"crypto/mldsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/account"
	"hanzo.ai/authz"

	iam "hanzo.ai/ai/internal/iam"
)

// issuer is the one this deployment expects by default (object.defaultJWTIssuer).
// A token carrying any other is refused by the issuer policy, which is the point of
// signing a real one.
const issuer = "https://hanzo.id"

// kid names the published key in every token this package signs.
const kid = "authtest"

var (
	once     sync.Once
	key      *mldsa.PrivateKey
	endpoint string // where the published key is served
	fail     error
)

// generate makes the key pair and publishes its public half at a JWKS endpoint of
// its own. The server lives as long as the process: the verifier's key cache is keyed
// by its URL, and every test in the process verifies against it.
func generate() {
	key, fail = authz.GenerateKey()
	if fail != nil {
		return
	}
	published := map[string]any{"keys": []authz.JWK{authz.PublicJWK(kid, key.PublicKey())}}
	endpoint = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/iam/.well-known/jwks" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(published)
	})).URL
}

// install points the verifier at the published key. It runs on every use, not once:
// the verifier is one process-wide global, and a test that stands up an IAM of its
// own, or resolves the deployment's, replaces it. A token minted here must be
// verifiable by the test that minted it, whatever ran before.
func install(t testing.TB) {
	t.Helper()
	once.Do(generate)
	if fail != nil {
		t.Fatalf("authtest: %v", fail)
	}
	iam.InitConfig(endpoint, "", "", "admin", "ai")
}

// Sign signs claims with the key the verifier trusts, naming it by kid. It is for a
// test that has to mint a credential this package's own happy path cannot: another
// brand's issuer, a window that has already closed, an audience nobody agreed to.
// Those claim sets are each a different attack and belong at the test that names
// them — what must not be duplicated is the INSTALL, because two installers race
// over one global and the loser verifies against a key that is no longer there.
func Sign(t testing.TB, claims jwt.Claims) string {
	t.Helper()
	return SignWith(t, nil, claims)
}

// SignWith signs claims with signer, naming the trusted key's kid, and nil is the
// trusted key. A signer other than the trusted one is what an attacker holds: a
// well-formed token that names a published key it was not signed by.
func SignWith(t testing.TB, signer *mldsa.PrivateKey, claims jwt.Claims) string {
	t.Helper()
	install(t)
	if signer == nil {
		signer = key
	}
	token := jwt.NewWithClaims(authz.SigningMethodMLDSA65, claims)
	token.Header["kid"] = kid
	signed, err := token.SignedString(signer)
	if err != nil {
		t.Fatalf("authtest: sign: %v", err)
	}
	return signed
}

// Token is a bearer credential for u, signed so the service will accept it, with
// the membership set IAM signs (Home).
func Token(t testing.TB, u iam.User) string {
	t.Helper()
	return Sign(t, iam.Claims{
		User:      u,
		Issuer:    issuer,
		Subject:   u.Owner + "/" + u.Name,
		IssuedAt:  jwt.NewNumericDate(time.Now()),
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		Orgs:      Home(u),
	})
}

// Bearer is Token as an Authorization header value.
func Bearer(t testing.TB, u iam.User) string {
	t.Helper()
	return "Bearer " + Token(t, u)
}

// Home is the membership set IAM signs into a person's token: their own org first,
// as its admin when the account is one and a member otherwise
// (store.MemberOrgRefs, HomeRole). A program's token carries none.
func Home(u iam.User) []account.OrgRef {
	if account.IsMachine(u.Type) || u.Owner == "" {
		return nil
	}
	role := "member"
	if u.IsAdmin {
		role = "admin"
	}
	return []account.OrgRef{{Org: u.Owner, Role: role}}
}
