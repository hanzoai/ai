package embedding

import (
	"context"
	"fmt"
)

type BaiduCloudEmbeddingProvider struct {
	subType string
}

func NewBaiduCloudEmbeddingProvider(subType string, apiKey string, secretKey string) (*BaiduCloudEmbeddingProvider, error) {
	return &BaiduCloudEmbeddingProvider{subType: subType}, nil
}

func (p *BaiduCloudEmbeddingProvider) GetPricing() string {
	return "Baidu Cloud embedding provider removed."
}

func (p *BaiduCloudEmbeddingProvider) QueryVector(text string, ctx context.Context, lang string) ([]float32, *EmbeddingResult, error) {
	return nil, nil, fmt.Errorf("baidu cloud embedding provider removed")
}
