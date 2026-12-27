package tts

import (
	"context"
	"fmt"
	"io"
)

type AlibabacloudTextToSpeechProvider struct {
	typ       string
	subType   string
	secretKey string
	voice     string
}

func NewAlibabacloudTextToSpeechProvider(typ string, subType string, secretKey string, voice string) (*AlibabacloudTextToSpeechProvider, error) {
	return &AlibabacloudTextToSpeechProvider{
		typ:       typ,
		subType:   subType,
		secretKey: secretKey,
		voice:     voice,
	}, nil
}

func (p *AlibabacloudTextToSpeechProvider) GetPricing() string {
	return "Alibaba Cloud TTS provider removed."
}

func (p *AlibabacloudTextToSpeechProvider) QueryAudio(text string, ctx context.Context, lang string) ([]byte, *TextToSpeechResult, error) {
	return nil, nil, fmt.Errorf("alibaba cloud tts provider removed")
}

func (p *AlibabacloudTextToSpeechProvider) QueryAudioStream(text string, ctx context.Context, writer io.Writer, lang string) (*TextToSpeechResult, error) {
	return nil, fmt.Errorf("alibaba cloud tts provider removed")
}
