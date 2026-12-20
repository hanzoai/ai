// Copyright 2026 Hanzo AI Inc. All Rights Reserved.

package iam

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
)

// publishesMLDSA65 stands up an IAM that publishes one ML-DSA-65 key, and
// returns a strict Pure-PQ client pointed at it.
func publishesMLDSA65(t *testing.T, public *mldsa.PublicKey, kid string) *Client {
	t.Helper()
	doc := map[string]any{"keys": []map[string]string{{
		"kty": "MLDSA",
		"alg": AlgMLDSA65,
		"use": "sig",
		"kid": kid,
		"x":   base64.RawURLEncoding.EncodeToString(public.Bytes()),
	}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/iam/.well-known/jwks" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(server.Close)
	return NewClient(server.URL, "", "", "", "", "")
}

// publishes stands up an IAM that publishes one legacy RSA key, and returns a
// client pointed at it.
func publishes(t *testing.T, public *rsa.PublicKey, kid string) *Client {
	t.Helper()
	doc := map[string]any{"keys": []map[string]string{{
		"kty": "RSA",
		"kid": kid,
		"n":   base64.RawURLEncoding.EncodeToString(public.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(public.E)).Bytes()),
	}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/iam/.well-known/jwks" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(server.Close)
	return NewClient(server.URL, "", "", "", "", "")
}

func signedWith(t *testing.T, key any, kid string, method jwt.SigningMethod, secret any) string {
	t.Helper()
	claims := &Claims{
		Owner: "acme", Name: "alice",
		Subject:   "alice",
		IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Minute)),
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}
	token := jwt.NewWithClaims(method, claims)
	if kid != "" {
		token.Header["kid"] = kid
	}
	if secret == nil {
		secret = key
	}
	signed, err := token.SignedString(secret)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// A token is who it says it is only because a key we published signed it. These
// are the ways that can be false. Default verification enforces strict MLDSA65.
func TestATokenIsOnlyAsGoodAsWhoSignedIt(t *testing.T) {
	ours, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	ourPub := ours.Public().(*mldsa.PublicKey)
	client := publishesMLDSA65(t, ourPub, "k1")

	t.Run("signed by the MLDSA65 key we publish", func(t *testing.T) {
		claims, err := client.ParseJwtToken(signedWith(t, ours, "k1", SigningMethodMLDSA65, nil))
		if err != nil {
			t.Fatalf("a token we signed was refused: %v", err)
		}
		if claims.Name != "alice" || claims.Owner != "acme" {
			t.Errorf("it resolved to %s/%s", claims.Owner, claims.Name)
		}
	})

	// Somebody else's key.
	t.Run("signed by a key we do not", func(t *testing.T) {
		if _, err := client.ParseJwtToken(signedWith(t, theirs, "k1", SigningMethodMLDSA65, nil)); err == nil {
			t.Fatal("a token signed by another key was accepted")
		}
	})

	// Naming a key we do not publish is not a way to skip the check.
	t.Run("naming a key we do not publish", func(t *testing.T) {
		if _, err := client.ParseJwtToken(signedWith(t, ours, "nobody", SigningMethodMLDSA65, nil)); err == nil {
			t.Fatal("a token naming an unpublished key was accepted")
		}
	})

	// The two classic ways to ask a verifier to stop verifying.
	t.Run("asking for no signature", func(t *testing.T) {
		token := jwt.NewWithClaims(jwt.SigningMethodNone, &Claims{Owner: "admin", Name: "z"})
		token.Header["kid"] = "k1"
		unsigned, err := token.SignedString(jwt.UnsafeAllowNoneSignatureType)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.ParseJwtToken(unsigned); err == nil {
			t.Fatal("an unsigned token was accepted")
		}
	})

	// Algorithm confusion: sign with HMAC, using the PUBLIC key as the secret.
	t.Run("asking for a symmetric algorithm", func(t *testing.T) {
		pub := pem.EncodeToMemory(&pem.Block{Type: "MLDSA65 PUBLIC KEY", Bytes: ourPub.Bytes()})
		confused := signedWith(t, nil, "k1", jwt.SigningMethodHS256, pub)
		if _, err := client.ParseJwtToken(confused); err == nil {
			t.Fatal("a token signed with the public key as an HMAC secret was accepted")
		}
	})

	t.Run("expired", func(t *testing.T) {
		claims := &Claims{
			Owner: "acme", Name: "alice",
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-2 * time.Hour)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Hour)),
		}
		token := jwt.NewWithClaims(SigningMethodMLDSA65, claims)
		token.Header["kid"] = "k1"
		stale, err := token.SignedString(ours)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.ParseJwtToken(stale); err == nil {
			t.Fatal("an expired token was accepted")
		}
	})

	t.Run("not a token at all", func(t *testing.T) {
		for _, s := range []string{"", "not-a-token", "a.b.c", strings.Repeat("x", 400)} {
			if _, err := client.ParseJwtToken(s); err == nil {
				t.Errorf("%q was accepted", s)
			}
		}
	})

	// Classical RS256 is rejected fail-closed by default and accepted ONLY when
	// AllowLegacyClassicalCrypto is explicitly enabled.
	t.Run("classical RS256 rejected by default and requires explicit opt-in", func(t *testing.T) {
		rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		rsaClient := publishes(t, &rsaKey.PublicKey, "rsa-k1")
		tok := signedWith(t, rsaKey, "rsa-k1", jwt.SigningMethodRS256, nil)

		if _, err := rsaClient.ParseJwtToken(tok); err == nil {
			t.Fatal("default strict MLDSA65 client accepted classical RS256 token")
		}

		rsaClient.AllowLegacyClassicalCrypto = true
		claims, err := rsaClient.ParseJwtToken(tok)
		if err != nil {
			t.Fatalf("explicit AllowLegacyClassicalCrypto client refused valid RS256 token: %v", err)
		}
		if claims.Name != "alice" || claims.Owner != "acme" {
			t.Errorf("resolved to %s/%s", claims.Owner, claims.Name)
		}
	})
}

// jwkToRSAPublicKey reconstructs the key from what IAM published, and a
// reconstruction that drifts is a signature that stops verifying.
func TestReadingAPublishedKey(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	back, err := jwkToRSAPublicKey(jwk{
		Kty: "RSA", Kid: "k1",
		N: base64.RawURLEncoding.EncodeToString(key.PublicKey.N.Bytes()),
		E: base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.PublicKey.E)).Bytes()),
	})
	if err != nil {
		t.Fatal(err)
	}
	if back.N.Cmp(key.PublicKey.N) != 0 || back.E != key.PublicKey.E {
		t.Error("the key came back different from the one published")
	}

	// Something that is not a key says so.
	if _, err := jwkToRSAPublicKey(jwk{Kty: "RSA", N: "!!!not base64!!!", E: "AQAB"}); err == nil {
		t.Error("a malformed modulus was read without complaint")
	}
}

// jwksURL is the one address a key is fetched from.
func TestWhereKeysAreFetchedFrom(t *testing.T) {
	const want = "https://hanzo.id/v1/iam/.well-known/jwks"
	for _, endpoint := range []string{"https://hanzo.id", "https://hanzo.id/", "https://hanzo.id///"} {
		if got := jwksURL(endpoint); got != want {
			t.Errorf("jwksURL(%q) = %q, want %q", endpoint, got, want)
		}
	}
}

// TestMixedJWKSMLDSA65PassesAndRefreshesOnRotation verifies the live hanzo.id
// JWKS shape (mixed RSA + MLDSA keys): an MLDSA65 token verifies cleanly,
// a legacy RS256 token fails closed under PQ-only default, and a newly rotated
// MLDSA65 kid triggers an immediate JWKS cache refresh instead of stalling.
func TestMixedJWKSMLDSA65PassesAndRefreshesOnRotation(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pq1, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	pq2, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}

	var rotated bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys := []map[string]string{
			{
				"kty": "RSA",
				"alg": "RS256",
				"use": "sig",
				"kid": "cert-hanzo",
				"n":   base64.RawURLEncoding.EncodeToString(rsaKey.PublicKey.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaKey.PublicKey.E)).Bytes()),
			},
			{
				"kty": "MLDSA",
				"alg": AlgMLDSA65,
				"use": "sig",
				"kid": "cert-hanzo-mldsa65",
				"x":   base64.RawURLEncoding.EncodeToString(pq1.Public().(*mldsa.PublicKey).Bytes()),
			},
		}
		if rotated {
			keys = append(keys, map[string]string{
				"kty": "MLDSA",
				"alg": AlgMLDSA65,
				"use": "sig",
				"kid": "cert-hanzo-mldsa65-v2",
				"x":   base64.RawURLEncoding.EncodeToString(pq2.Public().(*mldsa.PublicKey).Bytes()),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	t.Cleanup(server.Close)
	client := NewClient(server.URL, "", "", "", "", "")

	// 1. MLDSA65 passes cleanly against mixed JWKS.
	claims, err := client.ParseJwtToken(signedWith(t, pq1, "cert-hanzo-mldsa65", SigningMethodMLDSA65, nil))
	if err != nil {
		t.Fatalf("MLDSA65 token refused against mixed JWKS: %v", err)
	}
	if claims.Owner != "acme" || claims.Name != "alice" {
		t.Fatalf("unexpected claims: %s/%s", claims.Owner, claims.Name)
	}

	// 2. Legacy RS256 fails closed under PQ-only default.
	if _, err := client.ParseJwtToken(signedWith(t, rsaKey, "cert-hanzo", jwt.SigningMethodRS256, nil)); err == nil {
		t.Fatal("RS256 token accepted under PQ-only default")
	}

	// 3. Newly rotated MLDSA65 kid triggers cache refresh and passes immediately.
	rotated = true
	claims2, err := client.ParseJwtToken(signedWith(t, pq2, "cert-hanzo-mldsa65-v2", SigningMethodMLDSA65, nil))
	if err != nil {
		t.Fatalf("rotated MLDSA65 token refused after JWKS rotation: %v", err)
	}
	if claims2.Name != "alice" {
		t.Fatalf("unexpected rotated claims: %+v", claims2)
	}
}
