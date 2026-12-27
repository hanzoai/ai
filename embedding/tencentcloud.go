package embedding

import (
	"context"
	"fmt"
)

type TencentCloudEmbeddingProvider struct{}

func NewTencentCloudEmbeddingProvider(clientId, clientSecret string, lang string) (*TencentCloudEmbeddingProvider, error) {
	return &TencentCloudEmbeddingProvider{}, nil
}

func (p *TencentCloudEmbeddingProvider) GetPricing() string {
	return "Tencent Cloud embedding provider removed."
}

func (p *TencentCloudEmbeddingProvider) QueryVector(text string, ctx context.Context, lang string) ([]float32, *EmbeddingResult, error) {
	return nil, nil, fmt.Errorf("tencent cloud embedding provider removed")
}
