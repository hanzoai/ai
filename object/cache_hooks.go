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

package object

import "sync"

var (
	cacheHooksMu sync.Mutex
	cacheHooks   = map[string]map[int]func(){}
	nextHookID   int
)

// RegisterCacheInvalidationHook registers fn to run whenever kind (or "*")
// invalidates locally or across the cache bus. Returns an unregister function.
func RegisterCacheInvalidationHook(kind string, fn func()) func() {
	if kind == "" || fn == nil {
		return func() {}
	}
	cacheHooksMu.Lock()
	id := nextHookID
	nextHookID++
	if cacheHooks[kind] == nil {
		cacheHooks[kind] = map[int]func(){}
	}
	cacheHooks[kind][id] = fn
	cacheHooksMu.Unlock()
	return func() {
		cacheHooksMu.Lock()
		if m := cacheHooks[kind]; m != nil {
			delete(m, id)
			if len(m) == 0 {
				delete(cacheHooks, kind)
			}
		}
		cacheHooksMu.Unlock()
	}
}

func runCacheHooks(kind string) {
	cacheHooksMu.Lock()
	var fns []func()
	if kind == "*" {
		for _, m := range cacheHooks {
			for _, fn := range m {
				fns = append(fns, fn)
			}
		}
	} else {
		for _, fn := range cacheHooks[kind] {
			fns = append(fns, fn)
		}
		for _, fn := range cacheHooks["*"] {
			fns = append(fns, fn)
		}
	}
	cacheHooksMu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// NotifyCacheInvalidation applies local cache invalidation + hooks and
// broadcasts the event to peer pods on the cache bus.
func NotifyCacheInvalidation(kind string) {
	if kind == "" {
		return
	}
	applyInvalidation(kind)
	broadcastInvalidate(kind)
}
