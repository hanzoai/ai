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

// lookupCache keeps one in-flight read per key. Invalidating a row also
// detaches its in-flight read, so a request after a write never joins an
// older query. The older callers recheck the new row before returning.
type lookupCache[T any] struct {
	sync.RWMutex
	rows    map[string]T
	pending map[string]*lookupRead[T]
}

type lookupRead[T any] struct {
	done  chan struct{}
	row   T
	err   error
	stale bool
}

func newLookupCache[T any]() *lookupCache[T] {
	return &lookupCache[T]{rows: make(map[string]T), pending: make(map[string]*lookupRead[T])}
}

func (c *lookupCache[T]) get(key string, fresh func(T) bool, load func() (T, error)) (T, error) {
	for {
		c.RLock()
		row, ok := c.rows[key]
		c.RUnlock()
		if ok && fresh(row) {
			return row, nil
		}

		c.Lock()
		if row, ok = c.rows[key]; ok && fresh(row) {
			c.Unlock()
			return row, nil
		}
		read := c.pending[key]
		if read == nil {
			read = &lookupRead[T]{done: make(chan struct{})}
			c.pending[key] = read
			c.Unlock()
			c.fill(key, read, load)
		} else {
			c.Unlock()
			<-read.done
		}
		if !read.stale {
			return read.row, read.err
		}
	}
}

// DB and KMS calls run outside the lock. If the loader panics the
// pending slot still gets released and waiters retry without caching zero.
func (c *lookupCache[T]) fill(key string, read *lookupRead[T], load func() (T, error)) {
	loaded := false
	defer func() {
		c.Lock()
		if c.pending[key] == read {
			delete(c.pending, key)
			if loaded && read.err == nil {
				c.rows[key] = read.row
			}
		} else {
			loaded = false
		}
		read.stale = !loaded
		close(read.done)
		c.Unlock()
	}()
	read.row, read.err = load()
	loaded = true
}

func (c *lookupCache[T]) remove(key string) {
	c.Lock()
	delete(c.rows, key)
	delete(c.pending, key)
	c.Unlock()
}

func (c *lookupCache[T]) invalidate(match func(string) bool) {
	c.Lock()
	if match == nil {
		clear(c.rows)
		clear(c.pending)
	} else {
		for k := range c.rows {
			if match(k) {
				delete(c.rows, k)
			}
		}
		for k := range c.pending {
			if match(k) {
				delete(c.pending, k)
			}
		}
	}
	c.Unlock()
}
