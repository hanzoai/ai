// Copyright 2026 Hanzo AI Inc. All Rights Reserved.

package iam

import (
	"crypto/mldsa"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
)

// publishesAKP stands up an IAM that publishes the given ML-DSA-65 keys as AKP JWKs
// and returns a client pointed at it.
func publishesAKP(t *testing.T, keys map[string]*mldsa.PublicKey) *Client {
	t.Helper()
	var set []authz.JWK
	for kid, pk := range keys {
		set = append(set, authz.PublicJWK(kid, pk))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/iam/.well-known/jwks" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": set})
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { ForgetJWKSCache(server.URL) })
	return NewClient(server.URL, "", "", "", "", "")
}

func mldsaKey(t *testing.T) *mldsa.PrivateKey {
	t.Helper()
	k, err := authz.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func mldsaClaims() *Claims {
	return &Claims{
		Owner: "acme", Name: "alice",
		Subject:   "alice",
		IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Minute)),
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}
}

func signedMLDSA(t *testing.T, key *mldsa.PrivateKey, kid string) string {
	t.Helper()
	token := jwt.NewWithClaims(authz.SigningMethodMLDSA65, mldsaClaims())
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

	// A registered token's signature covers its registered header, so relabelling
	// it with the retired alg does not make it a retired token.
	t.Run("a registered token relabelled retired", func(t *testing.T) {
		token := signedMLDSA(t, ours, "k1")
		parts := strings.Split(token, ".")
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"MLDSA65","kid":"k1","typ":"JWT"}`))
		if _, err := client.ParseJwtToken(hdr + "." + parts[1] + "." + parts[2]); err == nil {
			t.Fatal("a relabelled token was accepted")
		}
	})

	t.Run("asking for no signature", func(t *testing.T) {
		token := jwt.NewWithClaims(jwt.SigningMethodNone, mldsaClaims())
		token.Header["kid"] = "k1"
		unsigned, err := token.SignedString(jwt.UnsafeAllowNoneSignatureType)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.ParseJwtToken(unsigned); err == nil {
			t.Fatal("an unsigned token was accepted")
		}
	})

	t.Run("asking for a symmetric algorithm", func(t *testing.T) {
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, mldsaClaims())
		token.Header["kid"] = "k1"
		confused, err := token.SignedString(ours.PublicKey().Bytes())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.ParseJwtToken(confused); err == nil {
			t.Fatal("a token HMAC-signed with the public key was accepted")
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
}

// An ML-DSA-65 token is verified only against the endpoint somebody stated: with
// none stated there is no key to read, and no certificate stands in for one.
func TestAnMLDSATokenNeedsAStatedEndpoint(t *testing.T) {
	t.Setenv("IAM_ENDPOINT", "")
	t.Setenv("IAM_ISSUER", "")
	key := mldsaKey(t)
	if _, err := NewClient("", "", "", "", "", "").ParseJwtToken(signedMLDSA(t, key, "k1")); err == nil {
		t.Fatal("an ML-DSA-65 token was accepted with no endpoint stated")
	}
}

// retiredIAM stands up an IAM that publishes keys the first way: {"kty":"MLDSA",
// "alg":"MLDSA65","x":<raw public key>}.
func retiredIAM(t *testing.T, keys map[string]*mldsa.PublicKey) *Client {
	t.Helper()
	var set []map[string]string
	for kid, pk := range keys {
		set = append(set, map[string]string{"kty": "MLDSA", "alg": "MLDSA65", "kid": kid,
			"x": base64.RawURLEncoding.EncodeToString(pk.Bytes())})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": set})
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { ForgetJWKSCache(server.URL) })
	return NewClient(server.URL, "", "", "", "", "")
}

// signedRetired signs claims the first way: header alg MLDSA65, the same ML-DSA-65
// over the same signing input.
func signedRetired(t *testing.T, key *mldsa.PrivateKey, kid string, claims *Claims) string {
	t.Helper()
	hdr := map[string]any{"alg": "MLDSA65", "typ": "JWT"}
	if kid != "" {
		hdr["kid"] = kid
	}
	h, _ := json.Marshal(hdr)
	p, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	sig, err := key.Sign(nil, []byte(in), nil)
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// A token IAM signed under the first spelling stays good for its lifetime, so it
// is read against a key published the first way, and only that.
func TestTheRetiredSpellingIsStillRead(t *testing.T) {
	ours, theirs := mldsaKey(t), mldsaKey(t)
	client := retiredIAM(t, map[string]*mldsa.PublicKey{"k1": ours.PublicKey()})

	claims, err := client.ParseJwtToken(signedRetired(t, ours, "k1", mldsaClaims()))
	if err != nil {
		t.Fatalf("a retired-spelling token we signed was refused: %v", err)
	}
	if claims.Name != "alice" || claims.Owner != "acme" {
		t.Errorf("it resolved to %s/%s", claims.Owner, claims.Name)
	}

	good := signedRetired(t, ours, "k1", mldsaClaims())
	parts := strings.Split(good, ".")
	forged := base64.RawURLEncoding.EncodeToString([]byte(`{"owner":"admin","name":"z","sub":"z","exp":99999999999}`))
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	stale := &Claims{Owner: "acme", Name: "alice", ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Hour))}
	for name, bad := range map[string]string{
		"another key":        signedRetired(t, theirs, "k1", mldsaClaims()),
		"an unpublished kid": signedRetired(t, ours, "nobody", mldsaClaims()),
		"no kid":             signedRetired(t, ours, "", mldsaClaims()),
		"a swapped payload":  parts[0] + "." + forged + "." + parts[2],
		"a short signature":  withSignature(good, sig[:len(sig)-1]),
		"an empty signature": withSignature(good, nil),
		"an expired token":   signedRetired(t, ours, "k1", stale),
	} {
		if _, err := client.ParseJwtToken(bad); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
