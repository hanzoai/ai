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
// So this signs one. It installs a certificate the verifier will trust and signs
// against the matching key, and the code under test then authenticates exactly the
// way it does in production: the same parse, the same signature check, the same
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
	"encoding/pem"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"hanzo.ai/account"

	iam "hanzo.ai/ai/internal/iam"
)

// issuer is the one this deployment expects by default (object.defaultJWTIssuer).
// A token carrying any other is refused by the issuer policy, which is the point of
// signing a real one.
const issuer = "https://hanzo.id"

var (
	once sync.Once
	key  *mldsa.PrivateKey
	fail error
)

// install generates the ML-DSA-65 key pair and points the verifier at its public half.
func install() {
	key, fail = mldsa.GenerateKey(mldsa.MLDSA65())
	if fail != nil {
		return
	}
	pub := key.Public().(*mldsa.PublicKey)
	iam.InitConfig("", "", "", string(pem.EncodeToMemory(&pem.Block{
		Type:  "MLDSA65 PUBLIC KEY",
		Bytes: pub.Bytes(),
	})), "admin", "ai")
}

// Signing is the ML-DSA-65 key the verifier trusts, for a test that has to mint
// a credential this package's own happy path cannot: another brand's issuer, a
// window that has already closed, an algorithm nobody agreed to.
func Signing(t testing.TB) *mldsa.PrivateKey {
	t.Helper()
	once.Do(install)
	if fail != nil {
		t.Fatalf("authtest: %v", fail)
	}
	return key
}

// Token is a bearer credential for u, signed with strict MLDSA65 so the service
// will accept it, with the membership set IAM signs (Home).
func Token(t testing.TB, u iam.User) string {
	t.Helper()
	once.Do(install)
	if fail != nil {
		t.Fatalf("authtest: %v", fail)
	}
	signed, err := jwt.NewWithClaims(iam.SigningMethodMLDSA65, iam.Claims{
		User:      u,
		Issuer:    issuer,
		Subject:   u.Owner + "/" + u.Name,
		IssuedAt:  jwt.NewNumericDate(time.Now()),
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		Orgs:      Home(u),
	}).SignedString(key)
	if err != nil {
		t.Fatalf("authtest: sign: %v", err)
	}
	return signed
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
