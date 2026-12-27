package model

import (
	"fmt"
	"io"
)

type VolcengineModelProvider struct {
	subType     string
	endpointID  string
	apiKey      string
	temperature float32
	topP        float32
}

func NewVolcengineModelProvider(subType, endpointID, apiKey string, temperature, topP float32) (*VolcengineModelProvider, error) {
	return &VolcengineModelProvider{
		subType:     subType,
		endpointID:  endpointID,
		apiKey:      apiKey,
		temperature: temperature,
		topP:        topP,
	}, nil
}

func (p *VolcengineModelProvider) GetPricing() string {
	return "Volcano Engine model provider removed."
}

func (p *VolcengineModelProvider) QueryText(question string, writer io.Writer, history []*RawMessage, prompt string, knowledgeMessages []*RawMessage, agentInfo *AgentInfo, lang string) (*ModelResult, error) {
	return nil, fmt.Errorf("volcano engine model provider removed")
}
