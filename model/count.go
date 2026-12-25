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

package model

import (
	"log/slog"
	"sync"
)

var uncounted sync.Once

// counter returns how text is counted for model, a name getCompatibleModel
// gave. Where no dictionary loads, text is counted by its length: what was
// delivered is never counted as nothing.
func counter(model string) func(string) int {
	tkm, err := getCachedEncodingForModel(model)
	if err != nil {
		uncounted.Do(func() {
			slog.Warn("tokens are estimated from length: the dictionary does not load", "model", model, "error", err)
		})
		return estimateTokens
	}
	return func(text string) int { return len(tkm.Encode(text, nil, nil)) }
}

// estimateTokens is four bytes to a token, rounded up.
func estimateTokens(text string) int { return (len(text) + 3) / 4 }
