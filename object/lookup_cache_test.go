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

import (
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestProviderWriteInvalidatesLookup(t *testing.T) {
	withFamilyTestStore(t)
	const name = "e2e-vendor"
	read := func(owner string) {
		t.Helper()
		got, err := GetModelProviderByNameForOrg("acme", name)
		if err != nil || (owner == "" && got != nil) || (owner != "" && (got == nil || got.Owner != owner)) {
			t.Fatalf("want owner %q, got provider present=%t err=%v", owner, got != nil, err)
		}
	}
	read("")
	for _, owner := range []string{"admin", "acme"} {
		if _, err := AddProvider(&Provider{Owner: owner, Name: name, Category: "Model", State: "Active"}); err != nil {
			t.Fatal(err)
		}
		read(owner)
	}
	p := &Provider{Owner: "acme", Name: name, Category: "Model", State: "Disabled"}
	if _, err := UpdateProvider(p.GetId(), p); err != nil {
		t.Fatal(err)
	}
	read("admin")
	p.State = "Active"
	if _, err := UpdateProvider(p.GetId(), p); err != nil {
		t.Fatal(err)
	}
	read("acme")
	if _, err := DeleteProvider(p); err != nil {
		t.Fatal(err)
	}
	read("admin")
}

func TestModelRouteWriteDuringRead(t *testing.T) {
	withFamilyTestStore(t)
	defer modelRouteCache.invalidate(nil)
	const owner = "built-in"
	read, resume := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		first := true
		routes, err := cachedModelRoutes(owner, func(org string) ([]*ModelRoute, error) {
			routes, err := GetModelRoutes(org)
			if first {
				first = false
				close(read)
				<-resume
			}
			return routes, err
		})
		if err == nil && (len(routes) != 1 || !routes[0].Priced) {
			err = errors.New("in-flight lookup returned stale absence")
		}
		done <- err
	}()
	<-read
	_, err := AddModelRoute(&ModelRoute{Owner: owner, ModelName: "e2e-model", Provider: "e2e-vendor", Enabled: true, Priced: true})
	close(resume)
	if readErr := <-done; readErr != nil || err != nil {
		t.Fatalf("add: %v read: %v", err, readErr)
	}
	route, err := ResolveModelRouteFromDB("e2e-model", "acme")
	if err != nil || route == nil || !route.Priced {
		t.Fatalf("zero-price route missing after insert: %v", err)
	}
}

func TestLookupCacheCoalescesAndDiscardsStaleFill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newLookupCache[int]()
		var calls atomic.Int32
		ready := make(chan struct{})
		const n = 64
		out := make(chan int, n)
		fresh := func(int) bool { return true }
		for range n {
			go func() {
				v, _ := c.get("acme/model", fresh, func() (int, error) { calls.Add(1); <-ready; return 1, nil })
				out <- v
			}()
		}
		synctest.Wait()
		c.remove("acme/model")
		// Post-write requests must not block on an old load.
		v, err := c.get("acme/model", fresh, func() (int, error) { calls.Add(1); return 2, nil })
		close(ready)
		if v != 2 || err != nil {
			t.Fatalf("after write: %v %v", v, err)
		}
		for range n {
			if <-out != 2 {
				t.Fatal("stale result")
			}
		}
		if calls.Load() != 2 {
			t.Fatalf("loads=%d, want 1 per generation", calls.Load())
		}
	})
}

func TestLookupCacheDoesNotCacheErrors(t *testing.T) {
	c := newLookupCache[int]()
	fail := errors.New("store busy")
	fresh := func(int) bool { return true }
	if _, err := c.get("x", fresh, func() (int, error) { return 0, fail }); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	if n, err := c.get("x", fresh, func() (int, error) { return 1, nil }); err != nil || n != 1 {
		t.Fatalf("recovery: %d %v", n, err)
	}
}

func TestProviderLookupQueryCount(t *testing.T) {
	withFamilyTestStore(t)
	const name = "e2e-vendor"
	if _, err := AddProvider(&Provider{Owner: "acme", Name: name, Category: "Model", State: "Active"}); err != nil {
		t.Fatal(err)
	}
	queries := captureSQL(t, func() {
		for range 50 {
			p, err := GetModelProviderByNameForOrg("acme", name)
			if err != nil || p == nil || p.Owner != "acme" {
				t.Fatalf("provider missing or shared mutation: %v", err)
			}
			p.Owner = "mutated-copy"
		}
	})
	if len(queries) != 1 {
		t.Fatalf("50 BYOK lookups made %d queries, want 1", len(queries))
	}
}
