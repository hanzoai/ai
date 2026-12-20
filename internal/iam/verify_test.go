// Copyright 2026 Hanzo AI Inc. All Rights Reserved.

package iam

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
)

// publishes stands up an IAM that publishes the given JWKs and returns a client
// pointed at it. Every request this process trusts is trusted because a signature
// verified against what an address like this published.
func publishes(t *testing.T, keys ...any) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/iam/.well-known/jwks" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { ForgetJWKSCache(server.URL) })
	return NewClient(server.URL, "", "", "", "")
}

// publishesAKP is publishes for ML-DSA-65 keys, as AKP JWKs.
func publishesAKP(t *testing.T, public map[string]*mldsa.PublicKey) *Client {
	t.Helper()
	var set []any
	for kid, pk := range public {
		set = append(set, authz.PublicJWK(kid, pk))
	}
	return publishes(t, set...)
}

func mldsaKey(t *testing.T) *mldsa.PrivateKey {
	t.Helper()
	k, err := authz.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func claimsFor() *Claims {
	return &Claims{
		Owner: "acme", Name: "alice",
		Subject:   "alice",
		IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Minute)),
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}
}

// signedMLDSA is an ML-DSA-65 token for alice, naming kid when kid is not empty.
func signedMLDSA(t *testing.T, key *mldsa.PrivateKey, kid string) string {
	t.Helper()
	token := jwt.NewWithClaims(authz.SigningMethodMLDSA65, claimsFor())
	if kid != "" {
		token.Header["kid"] = kid
	}
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// withSignature swaps a token's signature segment.
func withSignature(token string, sig []byte) string {
	i := strings.LastIndex(token, ".")
	return token[:i+1] + base64.RawURLEncoding.EncodeToString(sig)
}

// An ML-DSA-65 token is who it says it is only because an AKP key IAM published
// verifies it. These are the ways that can be false.
func TestAnMLDSATokenIsOnlyAsGoodAsWhoSignedIt(t *testing.T) {
	ours, theirs := mldsaKey(t), mldsaKey(t)
	client := publishesAKP(t, map[string]*mldsa.PublicKey{"k1": ours.PublicKey()})

	t.Run("signed by the key we publish", func(t *testing.T) {
		claims, err := client.ParseJwtToken(signedMLDSA(t, ours, "k1"))
		if err != nil {
			t.Fatalf("a token we signed was refused: %v", err)
		}
		if claims.Name != "alice" || claims.Owner != "acme" {
			t.Errorf("it resolved to %s/%s", claims.Owner, claims.Name)
		}
	})

	t.Run("signed by a key we do not publish", func(t *testing.T) {
		if _, err := client.ParseJwtToken(signedMLDSA(t, theirs, "k1")); err == nil {
			t.Fatal("a token signed by another key was accepted")
		}
	})

	t.Run("naming a key we do not publish", func(t *testing.T) {
		if _, err := client.ParseJwtToken(signedMLDSA(t, ours, "nobody")); err == nil {
			t.Fatal("a token naming an unpublished key was accepted")
		}
	})

	t.Run("naming no key", func(t *testing.T) {
		if _, err := client.ParseJwtToken(signedMLDSA(t, ours, "")); err == nil {
			t.Fatal("a token naming no key id was accepted")
		}
	})

	t.Run("tampered payload", func(t *testing.T) {
		parts := strings.Split(signedMLDSA(t, ours, "k1"), ".")
		forged := base64.RawURLEncoding.EncodeToString([]byte(`{"owner":"admin","name":"z","sub":"z","exp":99999999999}`))
		if _, err := client.ParseJwtToken(parts[0] + "." + forged + "." + parts[2]); err == nil {
			t.Fatal("a token with a swapped payload was accepted")
		}
	})

	t.Run("signature of the wrong length", func(t *testing.T) {
		token := signedMLDSA(t, ours, "k1")
		sig, err := base64.RawURLEncoding.DecodeString(token[strings.LastIndex(token, ".")+1:])
		if err != nil || len(sig) != mldsa.MLDSA65SignatureSize {
			t.Fatalf("test token signature is %d bytes", len(sig))
		}
		for name, bad := range map[string][]byte{
			"short": sig[:len(sig)-1],
			"long":  append(append([]byte{}, sig...), 0),
			"empty": nil,
		} {
			if _, err := client.ParseJwtToken(withSignature(token, bad)); err == nil {
				t.Errorf("a %s signature was accepted", name)
			}
		}
	})

	// The retired names a peer used briefly never existed in JOSE.
	t.Run("the retired algorithm name", func(t *testing.T) {
		token := signedMLDSA(t, ours, "k1")
		parts := strings.Split(token, ".")
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"MLDSA65","kid":"k1","typ":"JWT"}`))
		if _, err := client.ParseJwtToken(hdr + "." + parts[1] + "." + parts[2]); err == nil {
			t.Fatal("alg MLDSA65 was accepted")
		}
	})

	t.Run("asking for no signature", func(t *testing.T) {
		token := jwt.NewWithClaims(jwt.SigningMethodNone, claimsFor())
		token.Header["kid"] = "k1"
		unsigned, err := token.SignedString(jwt.UnsafeAllowNoneSignatureType)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.ParseJwtToken(unsigned); err == nil {
			t.Fatal("an unsigned token was accepted")
		}
	})

	// Algorithm confusion: sign with HMAC, using the PUBLIC key as the secret. A
	// verifier that picks its algorithm from the header verifies it.
	t.Run("asking for a symmetric algorithm", func(t *testing.T) {
		for _, method := range []jwt.SigningMethod{jwt.SigningMethodHS256, jwt.SigningMethodHS384, jwt.SigningMethodHS512} {
			token := jwt.NewWithClaims(method, claimsFor())
			token.Header["kid"] = "k1"
			confused, err := token.SignedString(ours.PublicKey().Bytes())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.ParseJwtToken(confused); err == nil {
				t.Errorf("a token %s-signed with the public key was accepted", method.Alg())
			}
		}
	})

	t.Run("expired", func(t *testing.T) {
		claims := &Claims{
			Owner: "acme", Name: "alice",
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-2 * time.Hour)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Hour)),
		}
		token := jwt.NewWithClaims(authz.SigningMethodMLDSA65, claims)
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
}

// The classical algorithms are not accepted from anyone, including a key IAM
// itself published: a token is only ever read as ML-DSA-65, and a classical entry
// in a published set resolves to no key.
func TestClassicalSignaturesAreRefused(t *testing.T) {
	ours := mldsaKey(t)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPub, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecPoint, err := ecKey.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}

	enc := base64.RawURLEncoding.EncodeToString
	client := publishes(t,
		authz.PublicJWK("k1", ours.PublicKey()),
		map[string]string{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "rsa1",
			"n": enc(rsaKey.N.Bytes()), "e": enc(big.NewInt(int64(rsaKey.E)).Bytes())},
		map[string]string{"kty": "EC", "crv": "P-256", "alg": "ES256", "use": "sig", "kid": "ec1",
			"x": enc(ecPoint[1:33]), "y": enc(ecPoint[33:])},
		map[string]string{"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "use": "sig", "kid": "ed1",
			"x": enc(edPub)},
	)

	// The published set holds a classical key beside ours and ours still verifies:
	// one entry that is not a usable key does not deny the rest.
	if _, err := client.ParseJwtToken(signedMLDSA(t, ours, "k1")); err != nil {
		t.Fatalf("a classical entry in the set denied the ML-DSA-65 key beside it: %v", err)
	}

	for name, tc := range map[string]struct {
		method jwt.SigningMethod
		key    any
		kid    string
	}{
		"RS256 by the published RSA key":    {jwt.SigningMethodRS256, rsaKey, "rsa1"},
		"RS512 by the published RSA key":    {jwt.SigningMethodRS512, rsaKey, "rsa1"},
		"PS256 by the published RSA key":    {jwt.SigningMethodPS256, rsaKey, "rsa1"},
		"ES256 by the published EC key":     {jwt.SigningMethodES256, ecKey, "ec1"},
		"EdDSA by the published OKP key":    {jwt.SigningMethodEdDSA, edKey, "ed1"},
		"RS256 naming the ML-DSA-65 key id": {jwt.SigningMethodRS256, rsaKey, "k1"},
		"ES256 naming the ML-DSA-65 key id": {jwt.SigningMethodES256, ecKey, "k1"},
		"EdDSA naming the ML-DSA-65 key id": {jwt.SigningMethodEdDSA, edKey, "k1"},
	} {
		t.Run(name, func(t *testing.T) {
			token := jwt.NewWithClaims(tc.method, claimsFor())
			token.Header["kid"] = tc.kid
			signed, err := token.SignedString(tc.key)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.ParseJwtToken(signed); err == nil {
				t.Fatalf("a %s token was accepted", tc.method.Alg())
			}
		})
	}
}

// An IAM that publishes only classical keys leaves nothing to verify against.
func TestAClassicalOnlySetVerifiesNothing(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	client := publishes(t, map[string]string{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "rsa1",
		"n": enc(rsaKey.N.Bytes()), "e": enc(big.NewInt(int64(rsaKey.E)).Bytes())})

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claimsFor())
	token.Header["kid"] = "rsa1"
	signed, err := token.SignedString(rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ParseJwtToken(signed); err == nil {
		t.Fatal("an RS256 token verified against a published RSA key")
	}
	if _, err := client.ParseJwtToken(signedMLDSA(t, mldsaKey(t), "rsa1")); err == nil {
		t.Fatal("an ML-DSA-65 token verified against a key id that publishes an RSA key")
	}
}

// A token is verified only against the endpoint somebody stated: with none stated
// there is no key to read, and nothing stands in for one.
func TestATokenNeedsAStatedEndpoint(t *testing.T) {
	t.Setenv("IAM_ENDPOINT", "")
	t.Setenv("IAM_ISSUER", "")
	key := mldsaKey(t)
	if _, err := NewClient("", "", "", "", "").ParseJwtToken(signedMLDSA(t, key, "k1")); err == nil {
		t.Fatal("a token was accepted with no endpoint stated")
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
