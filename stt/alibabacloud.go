package stt

import (
	"context"
	"fmt"
	"io"
)

type AlibabacloudSpeechToTextProvider struct {
	typ       string
	subType   string
	secretKey string
}

func NewAlibabacloudSpeechToTextProvider(typ string, subType string, secretKey string) (*AlibabacloudSpeechToTextProvider, error) {
	return &AlibabacloudSpeechToTextProvider{
		typ:       typ,
		subType:   subType,
		secretKey: secretKey,
	}, nil
}

func (p *AlibabacloudSpeechToTextProvider) GetPricing() string {
	return "Alibaba Cloud STT provider removed."
}

func (p *AlibabacloudSpeechToTextProvider) ProcessAudio(audioReader io.Reader, ctx context.Context, lang string, want []Timing) (*Transcript, *SpeechToTextResult, error) {
	return nil, nil, fmt.Errorf("alibaba cloud stt provider removed")
}
