// Copyright 2026 Hanzo AI Inc. All Rights Reserved.

package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testIAMServiceJWT = "eyJhbGciOiJFUzI1NiIsImtpZCI6ImNlcnQtYWRtaW4ifQ.eyJpc3MiOiJodHRwczovL2hhbnpvLmlkIiwic3ViIjoiYWRtaW4vaGFuem8tY2xvdWQiLCJ0eXBlIjoiYXBwbGljYXRpb24ifQ.test-sig"

// testIAMTokenServer starts a mock Hanzo IAM /v1/iam/oauth/token server that
// validates client_credentials Basic auth and mints testIAMServiceJWT.
func testIAMTokenServer(t *testing.T, wantID, wantSecret, jwt string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/iam/oauth/token" {
			http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
			return
		}
		calls.Add(1)
		id, secret, ok := r.BasicAuth()
		if !ok || id != wantID || secret != wantSecret {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil || r.Form.Get("grant_type") != "client_credentials" {
			http.Error(w, `{"error":"unsupported_grant_type"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": jwt,
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("IAM_URL", srv.URL)
	t.Setenv("IAM_CLIENT_ID", wantID)
	t.Setenv("IAM_CLIENT_SECRET", wantSecret)
	resetIAMServiceTokenCache()
	t.Cleanup(resetIAMServiceTokenCache)
	return srv, &calls
}

func TestIAMServiceTokenMintsCachesAndRefreshes(t *testing.T) {
	_, calls := testIAMTokenServer(t, "hanzo-cloud", "test-secret", testIAMServiceJWT)

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	prevNow := iamServiceNow
	iamServiceNow = func() time.Time { return now }
	t.Cleanup(func() { iamServiceNow = prevNow })

	tok1, err := iamServiceToken(context.Background())
	if err != nil || tok1 != testIAMServiceJWT {
		t.Fatalf("first mint = (%q, %v), want %q", tok1, err, testIAMServiceJWT)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}

	// Second call within TTL hits cache without another IAM round-trip.
	tok2, err := iamServiceToken(context.Background())
	if err != nil || tok2 != testIAMServiceJWT {
		t.Fatalf("cached mint = (%q, %v)", tok2, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("cached call hit IAM: calls = %d", calls.Load())
	}

	// Advance past expiry (3600s - 60s leeway): refreshes from IAM.
	now = now.Add(3550 * time.Second)
	tok3, err := iamServiceToken(context.Background())
	if err != nil || tok3 != testIAMServiceJWT {
		t.Fatalf("refresh mint = (%q, %v)", tok3, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("refresh did not hit IAM: calls = %d", calls.Load())
	}

	// Wrong secret fails closed with 401 from IAM.
	t.Setenv("IAM_CLIENT_SECRET", "wrong-secret")
	if _, err := iamServiceToken(context.Background()); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("wrong secret err = %v, want 401", err)
	}

	// Missing credentials fail closed without calling IAM.
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	if _, err := iamServiceToken(context.Background()); err == nil {
		t.Fatal("missing IAM credentials succeeded")
	}
}
