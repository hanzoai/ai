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

package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"hanzo.ai/ai/conf"
)

type cachedServiceToken struct {
	token     string
	expiresAt time.Time
}

var (
	iamServiceTokenMu    sync.Mutex
	iamServiceTokenCache = map[string]cachedServiceToken{}
	iamServiceNow        = time.Now
)

const (
	iamServiceTokenLeeway     = 60 * time.Second
	iamServiceTokenDefaultTTL = 5 * time.Minute
	iamServiceTokenWait       = 10 * time.Second
)

func resetIAMServiceTokenCache() {
	iamServiceTokenMu.Lock()
	defer iamServiceTokenMu.Unlock()
	clear(iamServiceTokenCache)
}

func iamTokenEndpoint() string {
	if u := strings.TrimRight(strings.TrimSpace(conf.GetConfigString("IAM_URL")), "/"); u != "" {
		return u + "/v1/iam/oauth/token"
	}
	if u := strings.TrimRight(strings.TrimSpace(os.Getenv("IAM_ISSUER")), "/"); u != "" {
		return u + "/v1/iam/oauth/token"
	}
	return "https://hanzo.id/v1/iam/oauth/token"
}

// iamServiceToken returns a cached or freshly minted Hanzo IAM client_credentials
// JWT for this service (IAM_CLIENT_ID / IAM_CLIENT_SECRET). Used to authenticate
// to first-party engine admin surfaces (/v1/admin/*) without static shared secrets.
func iamServiceToken(ctx context.Context) (string, error) {
	clientID, clientSecret := iamClientCreds()
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	if clientID == "" || clientSecret == "" {
		return "", fmt.Errorf("IAM client credentials (IAM_CLIENT_ID / IAM_CLIENT_SECRET) are not configured")
	}
	endpoint := iamTokenEndpoint()
	sum := sha256.Sum256([]byte(clientSecret))
	cacheKey := endpoint + "\x00" + clientID + "\x00" + hex.EncodeToString(sum[:8])

	now := iamServiceNow()
	iamServiceTokenMu.Lock()
	if entry, ok := iamServiceTokenCache[cacheKey]; ok && entry.token != "" && now.Before(entry.expiresAt) {
		iamServiceTokenMu.Unlock()
		return entry.token, nil
	}
	iamServiceTokenMu.Unlock()

	reqCtx, cancel := context.WithTimeout(ctx, iamServiceTokenWait)
	defer cancel()
	form := url.Values{"grant_type": {"client_credentials"}}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(clientID, clientSecret)

	resp, err := zenDiscoveryClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("IAM token request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read IAM token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("IAM token endpoint returned %d: %s", resp.StatusCode, upstreamErrorMessage(body))
	}
	var tr struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		return "", fmt.Errorf("decode IAM token response: %w", err)
	}
	token := strings.TrimSpace(tr.AccessToken)
	if token == "" {
		return "", fmt.Errorf("IAM token response carried no access_token")
	}
	ttl := iamServiceTokenDefaultTTL
	if tr.ExpiresIn > 0 {
		d := time.Duration(tr.ExpiresIn)*time.Second - iamServiceTokenLeeway
		if d < 10*time.Second {
			d = 10 * time.Second
		}
		ttl = d
	}

	iamServiceTokenMu.Lock()
	iamServiceTokenCache[cacheKey] = cachedServiceToken{token: token, expiresAt: now.Add(ttl)}
	iamServiceTokenMu.Unlock()
	return token, nil
}
