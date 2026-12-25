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
	"fmt"
	"strings"
	"sync"

	"github.com/pkoukk/tiktoken-go"
	"golang.org/x/sync/singleflight"
)

// tiktokenCache caches compiled *tiktoken.Tiktoken singletons so hot-path token
// counting does not rebuild CoreBPE's 100k–200k vocabulary maps, sorted byte
// tables, and regexes on every request.
//
// Steady-state lookups hit sync.Map lock-free. Cold misses coalesce through
// singleflight.Group so concurrent callers for the same encoding construct
// CoreBPE exactly once. Failed loads are never cached.
type tiktokenCache struct {
	encodings sync.Map // encodingName -> *tiktoken.Tiktoken
	group     singleflight.Group

	loadEncoding func(encoding string) (*tiktoken.Tiktoken, error)
}

var defaultTiktokenCache = &tiktokenCache{loadEncoding: tiktoken.GetEncoding}

// held is the encoding that stands for one asked for: itself where its
// dictionary is embedded, otherwise cl100k_base.
func held(encoding string) string {
	if encoding == tiktoken.MODEL_O200K_BASE {
		return encoding
	}
	return tiktoken.MODEL_CL100K_BASE
}

// resolveEncodingName mirrors tiktoken.EncodingForModel's lookup tables so
// distinct model names that map to the same BPE vocabulary (e.g. "gpt-4" and
// "gpt-3.5-turbo" -> "cl100k_base") share a single CoreBPE instance. A model
// the tables do not name is counted with cl100k_base.
func resolveEncodingName(model string) string {
	if encodingName, ok := tiktoken.MODEL_TO_ENCODING[model]; ok {
		return held(encodingName)
	}
	for prefix, encodingName := range tiktoken.MODEL_PREFIX_TO_ENCODING {
		if strings.HasPrefix(model, prefix) {
			return held(encodingName)
		}
	}
	return tiktoken.MODEL_CL100K_BASE
}

func (c *tiktokenCache) getEncoding(encoding string) (*tiktoken.Tiktoken, error) {
	encoding = held(encoding)
	if v, ok := c.encodings.Load(encoding); ok {
		return v.(*tiktoken.Tiktoken), nil
	}
	v, err, _ := c.group.Do(encoding, func() (any, error) {
		if v, ok := c.encodings.Load(encoding); ok {
			return v.(*tiktoken.Tiktoken), nil
		}
		tkm, err := c.loadEncoding(encoding)
		if err != nil {
			return nil, err
		}
		if tkm == nil {
			return nil, fmt.Errorf("tiktoken returned nil encoder for encoding %q", encoding)
		}
		c.encodings.Store(encoding, tkm)
		return tkm, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*tiktoken.Tiktoken), nil
}

func (c *tiktokenCache) getForModel(model string) (*tiktoken.Tiktoken, error) {
	return c.getEncoding(resolveEncodingName(model))
}

// getCachedEncoding returns the process-wide cached *tiktoken.Tiktoken for the
// given BPE encoding name (e.g. "cl100k_base", "o200k_base").
func getCachedEncoding(encoding string) (*tiktoken.Tiktoken, error) {
	return defaultTiktokenCache.getEncoding(encoding)
}

// getCachedEncodingForModel returns the process-wide cached *tiktoken.Tiktoken
// for the given model name.
func getCachedEncodingForModel(model string) (*tiktoken.Tiktoken, error) {
	return defaultTiktokenCache.getForModel(model)
}

// GetCachedEncodingForModel returns the process-wide cached *tiktoken.Tiktoken
// for the given model name so other packages (such as split) share the same
// compiled CoreBPE singletons without caching transient initialization errors.
func GetCachedEncodingForModel(model string) (*tiktoken.Tiktoken, error) {
	return getCachedEncodingForModel(model)
}
