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
	"github.com/hanzoai/go-openai"

	"hanzo.ai/ai/model"
	"hanzo.ai/ai/proxy"
)

func NewOpenAiEmbeddingProvider(typ string, subType string, secretKey string) (*LocalEmbeddingProvider, error) {
	return &LocalEmbeddingProvider{
		typ:       typ,
		subType:   subType,
		secretKey: secretKey,
	}, nil
}

func getProxyClientFromToken(row model.Row, authToken string) *openai.Client {
	config := openai.DefaultConfig(authToken)
	config.HTTPClient = model.Relayed(proxy.ProxyHttpClient, row, authToken)

	c := openai.NewClientWithConfig(config)
	return c
}
