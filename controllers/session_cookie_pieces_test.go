// Copyright 2026 Hanzo AI Inc. All Rights Reserved.

package controllers

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"hanzo.ai/ai/internal/authtest"
	iam "hanzo.ai/ai/internal/iam"
)

// longToken is a signed credential of about 5.3 KB, the size an ML-DSA-65 token
// has, and so more than a browser keeps in one cookie.
func longToken(t *testing.T) string {
	t.Helper()
	tok := authtest.Token(t, iam.User{Owner: "acme", Name: "alice", DisplayName: strings.Repeat("a", 4200)})
	if len(tok) < 5300 {
		t.Fatalf("the token is %d bytes, want at least 5300", len(tok))
	}
	return tok
}

// jarOf is the cookies a browser would hold after the response, as the Cookie
// header it sends back; it fails when a piece is more than a browser keeps.
func jarOf(t *testing.T, c *ApiController) []string {
	t.Helper()
	var jar []string
	c.Fiber().Response().Header.VisitAllCookie(func(_, value []byte) {
		ck, err := http.ParseSetCookie(string(value))
		if err != nil {
			t.Fatalf("Set-Cookie %q: %v", value, err)
		}
		if n := len(ck.Name) + len(ck.Value); n >= 4096 {
			t.Errorf("cookie %s is %d bytes, a browser drops it", ck.Name, n)
		}
		jar = append(jar, ck.Name+"="+ck.Value)
	})
	return jar
}

// The sign-in cookie carries a 5.3 KB token to the browser and back: the writer
// splits it, no piece passes what a browser keeps, the reader joins the pieces,
// and the joined token is the one the verifier accepts.
func TestALongTokenSurvivesTheSessionCookie(t *testing.T) {
	tok := longToken(t)

	out := visit("GET", "/v1/ai/get-account")
	if err := out.setIamTokenCookie(tok, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("a token that fits in pieces was refused: %v", err)
	}
	jar := jarOf(t, out)
	if len(jar) < 2 {
		t.Fatalf("a %d byte token went out as %d cookie, want pieces", len(tok), len(jar))
	}

	back := visit("GET", "/v1/ai/get-account")
	back.Fiber().Request().Header.Set("Cookie", strings.Join(jar, "; "))
	if got := back.sessionToken(); got != tok {
		t.Fatalf("the reader joined %d bytes, want the %d byte token", len(got), len(tok))
	}
	claims := back.GetSessionClaims()
	if claims == nil || claims.User.Owner != "acme" || claims.User.Name != "alice" {
		t.Fatalf("the joined token verified as %+v, want acme/alice", claims)
	}

	// A browser that kept only the first piece holds half a credential, which
	// verifies as nobody.
	half := visit("GET", "/v1/ai/get-account")
	half.Fiber().Request().Header.Set("Cookie", jar[0])
	if half.GetSessionClaims() != nil {
		t.Fatal("the first piece alone was accepted as a session")
	}

	// Signing out expires every piece the request carries.
	gone := back
	gone.clearIamTokenCookie()
	expired := 0
	gone.Fiber().Response().Header.VisitAllCookie(func(_, value []byte) {
		ck, err := http.ParseSetCookie(string(value))
		if err != nil {
			t.Fatal(err)
		}
		if ck.Value == "" && ck.MaxAge < 0 {
			expired++
		}
	})
	if expired != len(jar) {
		t.Fatalf("sign-out expired %d cookies, want the %d the request carries", expired, len(jar))
	}
}

// A token that needs more pieces than are ever read is refused, not stored in part.
func TestATokenTooLongForTheCookieIsRefused(t *testing.T) {
	c := visit("GET", "/v1/ai/get-account")
	err := c.setIamTokenCookie(strings.Repeat("a", 64<<10), time.Now().Add(time.Hour))
	if err == nil {
		t.Fatal("a token no cookie pieces can hold was accepted")
	}
	if got := string(c.Fiber().Response().Header.Peek("Set-Cookie")); got != "" {
		t.Fatalf("a refused token left a cookie behind: %q", got)
	}
}
