// Copyright 2023-2025 Hanzo AI Inc. All Rights Reserved.
// Portions Copyright 2023 The OpenAgent Authors. All Rights Reserved.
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

package embedding

import (
	"context"

	"hanzo.ai/ai/model"

	"hanzo.ai/ai/internal/gemini"
	"hanzo.ai/ai/proxy"
)

type GeminiEmbeddingProvider struct {
	model.Row
	subType   string
	secretKey string
}

func NewGeminiEmbeddingProvider(subType string, secretKey string) (*GeminiEmbeddingProvider, error) {
	p := &GeminiEmbeddingProvider{
		subType:   subType,
		secretKey: secretKey,
	}
	return p, nil
}

func (p *GeminiEmbeddingProvider) GetPricing() string {
	return `URL:
https://cloud.google.com/vertex-ai/generative-ai/pricing

Embedding Models:

| Model                | Output Price          |
|----------------------|-----------------------|
| multimodalembeddings | $0.0002/1K characters |
	`
}

func (p *GeminiEmbeddingProvider) calculatePrice(res *EmbeddingResult) error {
	pricePerThousandTokens := 0.0002
	res.Price = getPrice(res.TokenCount, pricePerThousandTokens)
	res.Currency = "USD"
	return nil
}

func (p *GeminiEmbeddingProvider) QueryVector(text string, ctx context.Context, lang string) ([]float32, *EmbeddingResult, error) {
	vectors, err := gemini.New(p.secretKey, model.Relayed(proxy.ProxyHttpClient, p.Row, p.secretKey)).
		Embed(ctx, p.subType, []*gemini.Content{gemini.Text(text, gemini.RoleUser)})
	if err != nil {
		return nil, nil, err
	}

	if len(vectors) == 0 || len(vectors[0]) == 0 {
		return nil, nil, ErrNoEmbedding
	}

	embeddingResult := &EmbeddingResult{TokenCount: 0}
	err = p.calculatePrice(embeddingResult)
	if err != nil {
		return nil, nil, err
	}

	return vectors[0], embeddingResult, nil
}
