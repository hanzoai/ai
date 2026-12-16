// Copyright 2026 Hanzo AI Inc. All Rights Reserved.

package controllers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/ai/object"
)

func withTierOrder(t *testing.T, order ...string) {
	t.Helper()
	SetTierOrder(order)
	t.Cleanup(func() { SetTierOrder(nil) })
}

// Our own credits (NVIDIA) are asked first, then the free lane, then every prepaid
// provider; premium needs cash, and fast mode alone asks it first.
func TestTheDefaultTierOrderAsksOurCreditsThenTheFreeLaneThenPrepaid(t *testing.T) {
	SetTierOrder(nil)
	for name, c := range map[string][2]string{
		"a payer with cash":        {KindsPaying(), "ours,free,premium"},
		"a plan with no cash":      {KindsPlan(), "ours,free"},
		"a payer nothing pays for": {KindsFree(), "ours,free"},
		"fast mode":                {KindsFast(), "premium,ours,free"},
	} {
		if c[0] != c[1] {
			t.Errorf("%s: kinds %q, want %q", name, c[0], c[1])
		}
	}
}

// The order is data: a version that reorders the kinds reorders every payer's walk, and a
// payer that may not use a kind never gets it back.
func TestEveryPayersKindsFollowTheTierOrder(t *testing.T) {
	withTierOrder(t, "free", "premium", "ours")
	for name, c := range map[string][2]string{
		"a payer with cash":        {KindsPaying(), "free,premium,ours"},
		"a plan with no cash":      {KindsPlan(), "free,ours"},
		"a payer nothing pays for": {KindsFree(), "free,ours"},
		"fast mode":                {KindsFast(), "premium,free,ours"},
	} {
		if c[0] != c[1] {
			t.Errorf("%s: kinds %q, want %q", name, c[0], c[1])
		}
	}
}

func TestATierOrderNamesEachKindOnce(t *testing.T) {
	for name, o := range map[string][]string{
		"short":    {"ours", "free"},
		"repeated": {"ours", "ours", "free"},
		"unknown":  {"ours", "free", "cheap"},
		"too long": {"ours", "free", "premium", "ours"},
		"empty":    {},
		"vendors":  {"nvidia", "openrouter", "other"},
		"cased":    {"ours", "free", "Premium"},
	} {
		if err := validOrder(o); err == nil {
			t.Errorf("%s order %v was taken", name, o)
		}
	}
	if err := validOrder([]string{"premium", "free", "ours"}); err != nil {
		t.Fatalf("a permutation was refused: %v", err)
	}
}

// fakeEngine is the engine's admin routes for one catalog, in memory.
type fakeEngine struct {
	mu   sync.Mutex
	cat  string
	puts []string
}

func (f *fakeEngine) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+testIAMServiceJWT {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		if r.URL.Path != engineAdmin+"/catalog" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, f.cat)
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			f.puts = append(f.puts, string(b))
			f.cat = string(b)
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

const ensoFile = `{"family":"enso","models":{"enso-flash":{"route":[{"provider":"nvidia","upstream":"n"},{"provider":"free","upstream":"f:free"}]}}}`

func ensoRouting(t *testing.T) *fakeEngine {
	t.Helper()
	withStore(t)
	f := &fakeEngine{cat: ensoFile}
	srv := f.serve(t)
	t.Setenv("ENSO_URL", srv.URL)
	testIAMTokenServer(t, "hanzo-cloud", "test-secret", testIAMServiceJWT)
	SetTierOrder(nil)
	t.Cleanup(func() { SetTierOrder(nil); object.SetRoutingPublisher(nil) })
	return f
}

func mustCanonical(t *testing.T, raw string) string {
	t.Helper()
	c, err := canonicalJSON([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The order is read, edited, versioned and served through the one catalog document: the
// family never sees it, every replica serves the newest version's on the event, an edit
// that names none leaves it as it was, and rolling back restores it.
func TestTheTierOrderIsEditedInTheEnsoCatalog(t *testing.T) {
	f := ensoRouting(t)
	ctx := context.Background()
	var (
		mu   sync.Mutex
		told []object.RoutingChanged
	)
	object.SetRoutingPublisher(func(_ context.Context, c object.RoutingChanged) {
		mu.Lock()
		defer mu.Unlock()
		told = append(told, c)
	})
	want := []string{"free", "ours", "premium"}

	v := RoutingRead(ctx, "enso")
	if v.Error != "" || !slices.Equal(orderOf(string(v.Catalog)), DefaultOrder) || !strings.Contains(string(v.Catalog), `"order"`) {
		t.Fatalf("a catalog with no version reads %q (%s)", v.Catalog, v.Error)
	}

	edit := withOrder([]byte(ensoFile), want)
	p, err := RoutingPropose(ctx, "enso", edit)
	if err != nil || !hasLine(p.Diff, "- ", `"ours"`) || !hasLine(p.Diff, "+ ", `"ours"`) || strings.Contains(f.cat, "order") {
		t.Fatalf("propose: %v\n%s\nthe family now serves %s", err, p.Diff, f.cat)
	}
	if !slices.Equal(TierOrder(), DefaultOrder) {
		t.Fatalf("a proposal changed the order in force: %v", TierOrder())
	}

	ver, st, err := RoutingApply(ctx, "enso", edit, 0, "admin/a", "free lane leads")
	if err != nil || st != http.StatusOK {
		t.Fatalf("apply %d %v", st, err)
	}
	if len(f.puts) != 1 || strings.Contains(f.puts[0], "order") {
		t.Fatalf("the family was sent %v: it never takes the order", f.puts)
	}
	if !slices.Equal(TierOrder(), want) || KindsPaying() != "free,ours,premium" {
		t.Fatalf("the order in force is %v", TierOrder())
	}
	if len(told) != 1 || told[0] != (object.RoutingChanged{Family: "enso", Version: ver.Id}) {
		t.Fatalf("the bus heard %v", told)
	}
	if !slices.Equal(orderOf(ver.Catalog), want) || ver.Sum != object.CatalogSum(mustCanonical(t, f.cat)) {
		t.Fatalf("the version holds %q with sum %s", ver.Catalog, ver.Sum)
	}
	if v = RoutingRead(ctx, "enso"); v.Drift || !slices.Equal(orderOf(string(v.Catalog)), want) {
		t.Fatalf("read after apply: drift %v, order %v", v.Drift, orderOf(string(v.Catalog)))
	}

	// An edit that names no order keeps the one in force, and its diff says nothing of it.
	other := []byte(strings.Replace(ensoFile, `"f:free"`, `"g:free"`, 1))
	if p, err = RoutingPropose(ctx, "enso", other); err != nil || strings.Contains(p.Diff, "order") || strings.Contains(p.Diff, `"premium"`) {
		t.Fatalf("an edit that names no order shows %v\n%s", err, p.Diff)
	}
	ver2, st, err := RoutingApply(ctx, "enso", other, ver.Id, "admin/a", "g")
	if err != nil || st != http.StatusOK || !slices.Equal(orderOf(ver2.Catalog), want) {
		t.Fatalf("apply %d %v, order %v", st, err, orderOf(ver2.Catalog))
	}

	// Another replica still holds the order it booted with. It serves the newest version's
	// on the event, and hearing it twice changes nothing.
	SetTierOrder(nil)
	ConvergeRouting(ctx, "enso")
	if !slices.Equal(TierOrder(), want) {
		t.Fatalf("a replica hearing the event serves %v", TierOrder())
	}
	ConvergeRouting(ctx, "enso")
	if !slices.Equal(TierOrder(), want) {
		t.Fatalf("hearing the event twice changed the order: %v", TierOrder())
	}

	// Applying an older version again serves its order again.
	back := withOrder([]byte(ensoFile), DefaultOrder)
	ver3, st, err := RoutingApply(ctx, "enso", back, ver2.Id, "admin/a", "back")
	if err != nil || st != http.StatusOK || !slices.Equal(TierOrder(), DefaultOrder) || !slices.Equal(orderOf(ver3.Catalog), DefaultOrder) {
		t.Fatalf("apply %d %v, order %v", st, err, TierOrder())
	}
}

// An order that does not name each kind once is refused and neither applied nor recorded;
// a family that takes no order refuses one.
func TestAnOrderThatIsNotAPermutationOfTheKindsIsRefused(t *testing.T) {
	f := ensoRouting(t)
	ctx := context.Background()
	for _, order := range [][]string{{"ours", "free"}, {"ours", "free", "free"}, {"nvidia", "free", "premium"}} {
		_, st, err := RoutingApply(ctx, "enso", withOrder([]byte(ensoFile), order), 0, "admin/a", "bad")
		if err == nil || st != http.StatusBadRequest {
			t.Fatalf("order %v answered %d %v", order, st, err)
		}
		if _, err := RoutingPropose(ctx, "enso", withOrder([]byte(ensoFile), order)); err == nil {
			t.Fatalf("order %v was proposed", order)
		}
	}
	if len(f.puts) != 0 {
		t.Fatalf("the family was sent %v", f.puts)
	}
	if vs, _ := object.RoutingVersions("enso", 10); len(vs) != 0 {
		t.Fatalf("a refused order was recorded: %d versions", len(vs))
	}
	if !slices.Equal(TierOrder(), DefaultOrder) {
		t.Fatalf("a refused order is in force: %v", TierOrder())
	}

	zen := &fakeZen{cat: `{"models":{"zen6":{"route":[{"upstream":"a:free"}]}}}`}
	Zen = zen.host()
	t.Setenv("ZEN_URL", "")
	t.Cleanup(func() { Zen = nil })
	if _, st, err := RoutingApply(ctx, "zen", withOrder([]byte(zen.cat), DefaultOrder), 0, "admin/a", "order"); err == nil || st != http.StatusBadRequest {
		t.Fatalf("zen took an order: %d %v", st, err)
	}
}
