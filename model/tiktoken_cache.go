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
// singleflight.Group so concurrent callers for the same encoding or model
// construct CoreBPE exactly once. Failed loads are never cached.
type tiktokenCache struct {
	encodings sync.Map // encodingName -> *tiktoken.Tiktoken
	models    sync.Map // modelName -> *tiktoken.Tiktoken (fallback when not in static tables)
	group     singleflight.Group

	loadEncoding func(encoding string) (*tiktoken.Tiktoken, error)
	loadForModel func(model string) (*tiktoken.Tiktoken, error)
}

var defaultTiktokenCache = &tiktokenCache{
	loadEncoding: tiktoken.GetEncoding,
	loadForModel: tiktoken.EncodingForModel,
}

// resolveEncodingName mirrors tiktoken.EncodingForModel's lookup tables so
// distinct model names that map to the same BPE vocabulary (e.g. "gpt-4" and
// "gpt-3.5-turbo" -> "cl100k_base") share a single CoreBPE instance.
func resolveEncodingName(model string) (string, bool) {
	if encodingName, ok := tiktoken.MODEL_TO_ENCODING[model]; ok {
		return encodingName, true
	}
	for prefix, encodingName := range tiktoken.MODEL_PREFIX_TO_ENCODING {
		if strings.HasPrefix(model, prefix) {
			return encodingName, true
		}
	}
	return "", false
}

func (c *tiktokenCache) getEncoding(encoding string) (*tiktoken.Tiktoken, error) {
	if v, ok := c.encodings.Load(encoding); ok {
		return v.(*tiktoken.Tiktoken), nil
	}
	v, err, _ := c.group.Do("enc:"+encoding, func() (any, error) {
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
	if encodingName, ok := resolveEncodingName(model); ok {
		return c.getEncoding(encodingName)
	}
	if v, ok := c.models.Load(model); ok {
		return v.(*tiktoken.Tiktoken), nil
	}
	v, err, _ := c.group.Do("model:"+model, func() (any, error) {
		if v, ok := c.models.Load(model); ok {
			return v.(*tiktoken.Tiktoken), nil
		}
		tkm, err := c.loadForModel(model)
		if err != nil {
			return nil, err
		}
		if tkm == nil {
			return nil, fmt.Errorf("tiktoken returned nil encoder for model %q", model)
		}
		c.models.Store(model, tkm)
		return tkm, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*tiktoken.Tiktoken), nil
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
