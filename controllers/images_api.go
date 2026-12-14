// Copyright 2023-2025 Hanzo AI Inc. All Rights Reserved.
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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	iam "hanzo.ai/ai/internal/iam"
	"hanzo.ai/ai/model"
	"hanzo.ai/ai/object"
	"hanzo.ai/ai/upstream"
	"hanzo.ai/decimal"
)

// This file completes the OpenAI-compatible surface alongside chat and
// embeddings: the /v1/images/generations endpoint. It rides the SAME
// authentication, model-routing, provider-resolution, balance-reservation, and
// usage-recording machinery as ChatCompletions and Embeddings (see
// openai_api.go / embeddings_api.go) — one auth+routing policy, one billing
// ledger. The only image-specific piece is the execution:
// model.GenerateImageForModel dispatches to the correct upstream shape — the
// fal-hosted diffusion models (zen3-image* / fal-ai/*) via DO's asynchronous
// image client, and the synchronous OpenAI shape (Stable Diffusion 3.5 Large,
// dall-e, gpt-image) via client.Images.Generate — and the response is the
// OpenAI images JSON shape {"created":<ts>,"data":[{"url":…}|{"b64_json":…}]}.

// imagesGenerationsRequest is the OpenAI /v1/images/generations request body.
// Only model + prompt are required; the rest are optional and passed through.
type imagesGenerationsRequest struct {
	Model          string `json:"model"`
	Prompt         string `json:"prompt"`
	N              int    `json:"n"`
	Size           string `json:"size"`
	ResponseFormat string `json:"response_format"`
}

// ImagesGenerations implements POST /v1/images/generations (OpenAI-compatible).
//
// Body: {"model": "...", "prompt": "...", "n"?: int, "size"?: "1024x1024",
//
//	"response_format"?: "url"|"b64_json"}
//
// It authenticates the caller, resolves the model to its upstream provider via
// the shared routing table (zen3-image* → do-ai fal diffusion), reserves the
// per-image budget, generates the image(s) through the do-ai async image
// client, records usage for billing, and returns the OpenAI images response.
// @Title ImagesGenerations
// @Tag OpenAI Compatible API
// @Description OpenAI compatible image generations API.
// @router /images/generations [post]
func (c *ApiController) ImagesGenerations() {
	token, ok := c.bearerToken()
	if !ok {
		return
	}
	if isPublishableKey(token) {
		c.rejectPublishableKey()
		return
	}

	var req imagesGenerationsRequest
	badReq := ""
	if err := json.Unmarshal(c.Body(), &req); err != nil {
		badReq = fmt.Sprintf("Failed to parse request: %s", parseProblem(err))
	} else if req.Model == "" {
		badReq = "images request requires a \"model\" field"
	} else if req.Prompt == "" {
		badReq = "images request requires a \"prompt\" field"
	}
	if badReq != "" {
		// Authenticate before reporting the client error: an invalid credential is
		// 401 regardless of body validity (never a probe-able 200/400).
		if authErr := c.authenticate(token); authErr != nil {
			c.ResponseAuthError(authErr)
			return
		}
		c.ResponseErrorWithStatus(http.StatusBadRequest, badReq)
		return
	}

	startTime := time.Now().UTC()
	orgId := c.GetOrg()

	provider, authUser, upstreamModel, isPremium, err := c.authResolveProvider(token, req.Model, orgId)
	if err != nil {
		c.ResponseAuthError(err)
		return
	}
	if paying(c.Context(), provider) {
		c.ResponseAuthError(laneOff(c.Context(), req.Model))
		return
	}
	if provider.Category != "Model" {
		c.ResponseError(fmt.Sprintf("Provider %s is not a model provider", provider.Name))
		return
	}
	if upstreamModel != "" {
		provider.SubType = upstreamModel
	} else if req.Model != "" {
		provider.SubType = req.Model
	}

	// Clamp n to [1,10] BEFORE any cost math so imageCostCents/reserveBudget are
	// never fed an unbounded n (mirrors the same clamp in doaiImageSubmit). This
	// makes the money-safety explicit rather than relying on int overflow.
	n := min(max(req.N, 1), 10)

	// Zen family: forward to the zen service, billed per image at the discovered
	// price. zen owns the SKU→upstream mapping; ai authenticates, meters, forwards.
	if provider.Type == "Zen" {
		c.serveZenMedia("images/generations", req.Model, c.Body(), n, orgId, authUser, isPremium, startTime)
		return
	}

	// OpenRouter family: translate /v1/images/generations into OpenRouter's
	// /v1/chat/completions with modalities:["image"], rotate keys via orSend, and
	// bill from usage.cost * margin (or imageCostCents fallback).
	if provider.Type == openrouterFam.typ {
		c.serveOpenRouterImages(req, n, authUser, isPremium, startTime)
		return
	}

	// ── Balance reservation ────────────────────────────────────────────
	// Reserve the exact per-image cost so concurrent image requests for one
	// subject can't double-spend a balance the async debit hasn't applied yet.
	// Settled with the ACTUAL produced-image cost on completion (fail-safe
	// release deferred). Images are billed per image, so the reservation is the
	// image cost, not a token estimate.
	var hold *budgetHold
	if authUser != nil {
		ledger := c.billingOrg(authUser)
		subject := authUser.PayerSubject(ledger)
		var ok bool
		if hold, ok = reserveFor(c.Context(), subject, imageCostCents(req.Model, n)); !ok {
			c.refuseFunds(ledger, "image cost", req.Model)
			return
		}
	}
	defer hold.settle(0)

	// Generate the image(s) via the do-ai async image client. The provider's
	// resolved key (never logged) and base URL drive submit → poll → retrieve.
	ctx, cancel := context.WithTimeout(context.Background(), 130*time.Second)
	defer cancel()

	upstreamURL := upstreamBase(provider)
	if upstreamURL == "" {
		c.ResponseError("No upstream endpoint configured for provider: " + provider.Name)
		return
	}

	result, err := model.GenerateImageForModel(ctx, upstreamURL, provider.ClientSecret, model.ImageGenRequest{
		UpstreamModel: provider.SubType,
		Prompt:        req.Prompt,
		N:             n,
		Size:          req.Size,
	})
	if err != nil {
		c.recordImageUsage(authUser, provider, req.Model, isPremium, 0, "error", err.Error(), startTime)
		c.ResponseError(fmt.Sprintf("Image generation failed: %s", err.Error()))
		return
	}

	// Bill for the images produced, capped at the requested n. The reservation
	// covered n; capping here guarantees the settle can never exceed the hold
	// even if the upstream ever returned more images than requested — the user
	// is never charged beyond what they asked for.
	billedCount := min(len(result.Images), n)
	hold.settle(imageCostCents(req.Model, billedCount))

	c.recordImageUsage(authUser, provider, req.Model, isPremium, billedCount, "success", "", startTime)

	c.jsonResponse(map[string]any{
		"created": time.Now().Unix(),
		"data":    imageResponseData(result),
	})
}

// imageResponseData projects the generated images into the OpenAI images data
// array: each element carries "url" or "b64_json" per what the upstream
// returned (fal returns url).
func imageResponseData(result *model.ImageGenResult) []map[string]string {
	data := make([]map[string]string, 0, len(result.Images))
	for _, im := range result.Images {
		entry := map[string]string{}
		if im.URL != "" {
			entry["url"] = im.URL
		}
		if im.B64JSON != "" {
			entry["b64_json"] = im.B64JSON
		}
		data = append(data, entry)
	}
	return data
}

// upstreamBase returns the provider's base URL for the async image API
// (the do-ai provider's ProviderUrl, e.g. https://inference.do-ai.run/v1). It
// reuses endpoint so provider URL handling lives in exactly one place; the async
// client appends /async-invoke itself, so the empty path yields the clean base
// with the provider's /v1 normalization applied.
func upstreamBase(provider *object.Provider) string {
	base := upstream.Endpoint(provider, "")
	// endpoint returns "<base>/" for the empty path; trim the trailing slash so
	// the caller's join — "/async-invoke", "/videos" — is clean.
	for len(base) > 0 && base[len(base)-1] == '/' {
		base = base[:len(base)-1]
	}
	return base
}

// recordImageUsage records a single image-generation usage event for billing +
// observability, mirroring the embeddings/rerank recording. imageCount drives the
// per-image cost, so a generation that failed before any image came back bills nothing
// while still filing its row: recordUsage prices the outcome, it does not filter it.
func (c *ApiController) recordImageUsage(authUser *iam.User, provider *object.Provider, userModel string, isPremium bool, imageCount int, status, errMsg string, startTime time.Time) {
	if authUser == nil {
		return
	}
	rec := &usageRecord{
		Owner:        c.billingOrg(authUser),
		Organization: authUser.Owner,
		Model:        userModel,
		Provider:     provider.Name,
		Origin:       provider.Origin(),
		ImageCount:   imageCount,
		Currency:     "USD",
		Premium:      isPremium,
		Status:       status,
		ErrorMsg:     errMsg,
		ClientIP:     c.Fiber().IP(),
		RequestID:    uuid.NewString(),
	}
	rec.bind(c.Context(), authUser)
	recordUsage(rec)
	recordTrace(c.Context(), rec, startTime)
}

// serveOpenRouterImages serves POST /v1/images/generations for OpenRouter image SKUs
// via OpenRouter's /v1/chat/completions API (modalities: ["image"]), extracting the
// generated image data URLs / URLs into OpenAI's {"created", "data"} shape.
func (c *ApiController) serveOpenRouterImages(req imagesGenerationsRequest, n int, authUser *iam.User, isPremium bool, start time.Time) {
	openrouterFam.warm()
	zm, listed := openrouterFam.lookup(req.Model)
	free := listed && !zm.priced()
	sku := openrouterFam.sku(req.Model)

	var hold *budgetHold
	ledger := ""
	if authUser != nil {
		ledger = c.billingOrg(authUser)
		if !free {
			var ok bool
			if hold, ok = reserveFor(c.Context(), authUser.PayerSubject(ledger), max(imageCostCents(req.Model, n), 1)); !ok {
				c.refuseFunds(ledger, "image cost", req.Model)
				return
			}
			defer hold.settle(0)
		}
	}

	payload := map[string]any{
		"model":      sku,
		"messages":   []map[string]string{{"role": "user", "content": req.Prompt}},
		"modalities": []string{"image"},
		"provider":   map[string]any{"data_collection": collection(free)},
	}
	if ar := imageAspectRatio(req.Size); ar != "" {
		payload["image_config"] = map[string]any{"aspect_ratio": ar}
	}
	b, err := json.Marshal(payload)
	if err != nil {
		c.ResponseError(fmt.Sprintf("Failed to encode image request: %s", err.Error()))
		return
	}

	ctx, cancel := context.WithTimeout(c.Context(), 120*time.Second)
	defer cancel()
	resp, _, err := orSend(ctx, http.MethodPost, "/v1/chat/completions", b, "")
	if err != nil {
		c.ResponseFailure(&apiError{status: http.StatusServiceUnavailable, code: codeExhausted, msg: fmt.Sprintf("model %q is temporarily unavailable; try again shortly", req.Model)})
		return
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity {
			c.ResponseErrorWithStatus(http.StatusBadRequest, fmt.Sprintf("model %q refused the request: %s", req.Model, upstreamErrorMessage(raw)))
			return
		}
		c.ResponseFailure(&apiError{status: http.StatusServiceUnavailable, code: codeExhausted, msg: fmt.Sprintf("model %q is temporarily unavailable; try again shortly", req.Model)})
		return
	}

	var out struct {
		Choices []struct {
			Message struct {
				Images []struct {
					ImageURL struct {
						URL string `json:"url"`
					} `json:"image_url"`
				} `json:"images"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			Cost        json.Number `json:"cost"`
			CostDetails struct {
				Upstream json.Number `json:"upstream_inference_cost"`
			} `json:"cost_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		c.ResponseFailure(&apiError{status: http.StatusBadGateway, code: codeExhausted, msg: fmt.Sprintf("model %q returned an unreadable image response", req.Model)})
		return
	}

	data := make([]map[string]string, 0, n)
	for _, ch := range out.Choices {
		for _, im := range ch.Message.Images {
			u := strings.TrimSpace(im.ImageURL.URL)
			if u == "" {
				continue
			}
			if strings.HasPrefix(u, "data:") && !strings.EqualFold(strings.TrimSpace(req.ResponseFormat), "url") {
				if idx := strings.IndexByte(u, ','); idx >= 0 {
					data = append(data, map[string]string{"b64_json": u[idx+1:]})
					continue
				}
			}
			data = append(data, map[string]string{"url": u})
		}
	}
	if len(data) == 0 {
		c.ResponseFailure(&apiError{status: http.StatusBadGateway, code: codeExhausted, msg: fmt.Sprintf("model %q returned no images", req.Model)})
		return
	}

	var stated *int64
	var costUSD decimal.Decimal
	costStr := strings.TrimSpace(out.Usage.Cost.String())
	if costStr == "" {
		costStr = strings.TrimSpace(out.Usage.CostDetails.Upstream.String())
	}
	if costStr != "" {
		if d, derr := decimal.Parse(costStr); derr == nil && d.Sign() > 0 {
			costUSD = d
			v := nanoUp(d)
			stated = &v
		}
	}

	billed := int64(0)
	if !free {
		switch {
		case stated != nil && listed && zm.ID != "":
			billed = zm.bill(stated, tokens{})
		case stated != nil:
			margin, merr := openrouterMarkup()
			if merr != nil || margin.Sign() <= 0 {
				margin = platform(false)
			}
			billed = nanoUp(costUSD.Mul(margin))
		default:
			billed = imageCostCents(req.Model, len(data)) * nanoPerCent
		}
	}
	hold.settleNano(billed)

	if authUser != nil {
		rec := &usageRecord{
			Owner:           ledger,
			Organization:    authUser.Owner,
			Model:           req.Model,
			Provider:        openrouterFam.name,
			Origin:          "openrouter.ai",
			ImageCount:      len(data),
			Currency:        "USD",
			Premium:         !free,
			Status:          "success",
			ClientIP:        c.Fiber().IP(),
			RequestID:       uuid.NewString(),
			BilledNanoExact: &billed,
			CostNanoExact:   costed(stated, openrouterFam.name),
			Free:            free,
		}
		rec.bind(c.Context(), authUser)
		recordUsage(rec)
		recordTrace(c.Context(), rec, start)
	}

	c.jsonResponse(map[string]any{
		"created": time.Now().Unix(),
		"data":    data,
	})
}

func imageAspectRatio(size string) string {
	s := strings.TrimSpace(size)
	if s == "" {
		return ""
	}
	if strings.Contains(s, ":") {
		return s
	}
	switch strings.ToLower(s) {
	case "1024x1024", "512x512", "256x256":
		return "1:1"
	case "1792x1024":
		return "16:9"
	case "1024x1792":
		return "9:16"
	case "1536x1024":
		return "3:2"
	case "1024x1536":
		return "2:3"
	}
	return ""
}
