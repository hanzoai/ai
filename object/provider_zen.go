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
	"context"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
	"hanzo.ai/ai/conf"
	"hanzo.ai/dbx"
)

// familyProvider resolves a model family's provider. The ADMIN ROW IS THE ONE
// CONTROL: if an admin-owned row exists for this family, it decides — its State
// gates the family, and its ProviderUrl/ClientSecret address it, so an operator
// turns a family on or off, or repoints it, from admin.hanzo.ai like any other
// Model provider. Deployment configuration (a base-URL key + a service-key key)
// is the BOOTSTRAP default, used only when no row has been written yet.
//
// It used to read configuration and nothing else, on the reasoning that "a family
// is not a database row: its address is configuration, so this repository carries
// no routing detail". The second half still holds — a row is runtime data and
// never lands in the repo, so nothing is disclosed by reading one — but the first
// half cost us the admin surface. /v1/admin/ai/providers listed `openrouter` and
// offered a toggle that flipped a row this function never read, so enabling a
// family from the console did nothing and reported success. A control that
// silently does nothing is worse than no control.
//
// Returns nil when the family is neither configured nor rowed, and nil when its
// row is disabled — the same shape as a missing provider, which is what every
// caller already handles. Zen, Enso and OpenRouter are the three instances.
func familyProvider(name, typ, urlKey, keyKey string) *Provider {
	base := strings.TrimRight(strings.TrimSpace(conf.GetConfigString(urlKey)), "/")
	// The credential resolves through the ONE precedence rule (resolveSecretName):
	// the embedded KMS store first, the environment second. It read the
	// environment alone, which is the one place a provider credential cannot be
	// governed — a value in the process environment is readable by anything that
	// can reach the process, is outside the per-secret policy KMS already keeps,
	// and leaves no record of who read it. Sealing the key in KMS now moves it out
	// of the environment without any further change here; leaving it in the
	// environment keeps working, because absence in the store falls through.
	key := strings.TrimSpace(resolveKey(keyKey))

	// The admin row wins where it speaks.
	if row := familyRow(name); row != nil {
		if row.Category == "Model" && row.State != "" && row.State != "Active" {
			return nil // disabled from the console: the family serves nothing
		}
		if u := strings.TrimRight(strings.TrimSpace(row.ProviderUrl), "/"); u != "" {
			base = u
		}
		if s := strings.TrimSpace(row.ClientSecret); s != "" {
			key = s
		}
	}

	if base == "" {
		return nil
	}
	p := &Provider{
		Owner:        "admin",
		Name:         name,
		Category:     "Model",
		Type:         typ,
		State:        "Active",
		ProviderUrl:  base,
		ClientSecret: key,
	}

	// An operator stores the key as a kms:// reference (secrets live in KMS, never
	// in a row), and the family relay sends ClientSecret STRAIGHT into an
	// Authorization header. Resolve here, in the one constructor, so no caller can
	// forget: an unresolved reference would authenticate as the literal string
	// "kms://…" — a guaranteed upstream 401 that also puts the reference on the
	// wire. A no-op for a plain key, which is what deployment config supplies.
	// Fails CLOSED: a family whose key cannot be resolved serves nothing rather
	// than leaking the reference.
	if err := ResolveProviderSecret(p); err != nil {
		return nil
	}
	if strings.HasPrefix(p.ClientSecret, "kms://") {
		return nil
	}
	return p
}

type familyRowEntry struct {
	row       *Provider // nil negative-caches "no admin row exists"
	fetchedAt time.Time
	db        *dbx.DB
	remoteDB  *dbx.DB
}

var (
	familyRowCacheMu sync.RWMutex
	familyRowCache   = make(map[string]familyRowEntry)
	familyRowGroup   singleflight.Group
	familyRowTTL     = 5 * time.Second
)

// invalidateFamilyRowCache evicts one family's cached admin row (or all when
// name == "") so admin mutations take effect immediately on this replica.
func invalidateFamilyRowCache(name string) {
	familyRowCacheMu.Lock()
	if name == "" {
		familyRowCache = make(map[string]familyRowEntry)
	} else {
		delete(familyRowCache, name)
	}
	familyRowCacheMu.Unlock()
}

// familyRow is the admin-owned row for a family, or nil when there is none.
// getProvider is the direct store read, NOT GetModelProviderByName — which
// resolves families through familyProvider and would recurse. The store may not
// exist yet (boot, tests), and then there is no row.
//
// Results (including absence) are cached for familyRowTTL and coalesced via
// singleflight so hot-path catalog builds and per-request routing do not issue
// thousands of identical dbx.SelectQuery.One queries for the 4 family rows.
// Transient DB errors are never cached; entries are invalidated on provider
// writes and automatically miss if the underlying DB handle changes.
func familyRow(name string) *Provider {
	if adapter == nil || adapter.db == nil {
		return nil
	}
	db := adapter.db
	var remoteDB *dbx.DB
	if providerAdapter != nil {
		remoteDB = providerAdapter.db
	}

	familyRowCacheMu.RLock()
	entry, ok := familyRowCache[name]
	familyRowCacheMu.RUnlock()
	if ok && entry.db == db && entry.remoteDB == remoteDB && time.Since(entry.fetchedAt) < familyRowTTL {
		if entry.row == nil {
			return nil
		}
		cp := *entry.row
		return &cp
	}

	v, err, _ := familyRowGroup.Do(name, func() (any, error) {
		familyRowCacheMu.RLock()
		e, hit := familyRowCache[name]
		familyRowCacheMu.RUnlock()
		if hit && e.db == db && e.remoteDB == remoteDB && time.Since(e.fetchedAt) < familyRowTTL {
			return e.row, nil
		}

		row, err := getProvider("admin", name)
		if err != nil {
			return nil, err
		}
		var stored *Provider
		if row != nil && row.Name == name {
			cp := *row
			stored = &cp
		}

		familyRowCacheMu.Lock()
		familyRowCache[name] = familyRowEntry{
			row:       stored,
			fetchedAt: time.Now(),
			db:        db,
			remoteDB:  remoteDB,
		}
		familyRowCacheMu.Unlock()
		return stored, nil
	})
	if err != nil || v == nil {
		return nil
	}
	row := v.(*Provider)
	if row == nil {
		return nil
	}
	cp := *row
	return &cp
}

// OpenRouterKeys names the OpenRouter credentials in the order a request tries
// them: OPENROUTER_API_KEY, the funded account, then OPENROUTER_API_KEY_2 through
// _8. Each is a separate account. A name with no value is skipped (FamilyKeys) and
// its absence is cached, so another account joins the pool by writing its key under
// the next name at the provider keys path (PROVIDER_KEYS_PATH, hanzo/prod:/ai).
var OpenRouterKeys = keySeries("OPENROUTER_API_KEY", 8)

// OpenRouterKeyList is the entry that holds further OpenRouter keys, one a line:
// the list zen and enso walk, so every account any family can spend, ai can too.
const OpenRouterKeyList = "OPENROUTER_API_KEYS"

// keySeries is name, then name_2 through name_n.
func keySeries(name string, n int) []string {
	out := []string{name}
	for i := 2; i <= n; i++ {
		out = append(out, name+"_"+strconv.Itoa(i))
	}
	return out
}

// FamilyKeys returns the credentials a family's requests try, in order, each
// resolved the way familyProvider resolves its one key (resolveKey).
// A name with no value is skipped and a value repeated under a second name is
// tried once. list, when named, holds further keys one a line, tried after names. It returns nil when the family's admin row supplies the key:
// that key is then the only one, carried on the provider as before.
func FamilyKeys(family string, names []string, list string) []string {
	if row := familyRow(family); row != nil && strings.TrimSpace(row.ClientSecret) != "" {
		return nil
	}
	accounts := Accounts(names, list)
	out := make([]string, 0, len(accounts))
	for _, a := range accounts {
		out = append(out, a.Key)
	}
	return out
}

// AccountOf is the name among names whose key is key — the account a request was
// sent on, said without its key — or "" when none resolves to it.
func AccountOf(names []string, list, key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	for _, a := range Accounts(names, list) {
		if a.Key == key {
			return a.Name
		}
	}
	return ""
}

// AnthropicKeys names Anthropic's own API keys in the order a request tries them:
// ANTHROPIC_API_KEY, then _2 and _3, each read the way an OpenRouter key is
// (resolveKey). AnthropicKeyList names one more entry, which holds further keys,
// one a line. A key joins the pool by being written under the next name, or as
// another line of the list, at the provider keys path.
var AnthropicKeys = keySeries("ANTHROPIC_API_KEY", 3)

// AnthropicKeyList is the entry that holds further Anthropic keys, one a line.
const AnthropicKeyList = "ANTHROPIC_API_KEYS"

// OpenAIKeys names OpenAI's own API keys in the order a request tries them:
// OPENAI_API_KEY, then _2 and _3, read as AnthropicKeys are. OpenAIKeyList holds
// further keys, one a line.
var OpenAIKeys = keySeries("OPENAI_API_KEY", 3)

// OpenAIKeyList is the entry that holds further OpenAI keys, one a line.
const OpenAIKeyList = "OPENAI_API_KEYS"

// Account is one credential of a vendor's pool: its place in the pool, counted
// from 1 in the order the pool is declared, the name it is declared under, and
// its key. Place and Name say which account a request ran on; Key never leaves
// the request that is sent with it.
type Account struct {
	Place int
	Name  string
	Key   string
}

// Accounts resolves a pool: each of names that holds a key, in order, then each
// line of the entry named list. A name's place is its position among names
// whether or not the names before it hold a key, so an account keeps its place
// when another is removed; a line's place follows the names. A key held under
// two names is one account, the first.
func Accounts(names []string, list string) []Account {
	var out []Account
	seen := map[string]bool{}
	add := func(place int, name, key string) {
		if key = strings.TrimSpace(key); key == "" || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, Account{Place: place, Name: name, Key: key})
	}
	for i, n := range names {
		add(i+1, n, resolveKey(n))
	}
	if list != "" {
		line := 0
		for _, key := range strings.Split(resolveKey(list), "\n") {
			if strings.TrimSpace(key) == "" {
				continue
			}
			line++
			add(len(names)+line, list+"#"+strconv.Itoa(line), key)
		}
	}
	return out
}

// familyProviderFns is the ONE list of model families known to provider
// resolution, keyed by the family's provider name. GetModelProviderByName reads
// it instead of hand-writing the names, so a family added here is resolvable
// everywhere by construction. Keep it in step with controllers.modelFamilies —
// TestFamilyProviderFnsCoverEveryFamily fails when it is not.
var familyProviderFns = map[string]func() *Provider{
	"zen":        ZenProvider,
	"enso":       EnsoProvider,
	"openrouter": OpenRouterProvider,
}

// FamilyProviderNames returns the family names provider resolution knows about.
// Exported so the controllers package — which owns the modelFamilies list and
// cannot be imported from here — can assert the two agree.
func FamilyProviderNames() []string {
	names := make([]string, 0, len(familyProviderFns))
	for n := range familyProviderFns {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// ZenProvider is the open Zen family's virtual provider (ZEN_URL / ZEN_API_KEY).
func ZenProvider() *Provider { return familyProvider("zen", "Zen", "ZEN_URL", "ZEN_API_KEY") }

// EnsoProvider is the proprietary Enso family's virtual provider (ENSO_URL /
// ENSO_API_KEY) — the SAME zen serving binary run with ZEN_FAMILY=enso.
func EnsoProvider() *Provider { return familyProvider("enso", "Enso", "ENSO_URL", "ENSO_API_KEY") }

// OpenRouterProvider is the OpenRouter catalog's provider (OPENROUTER_URL /
// OPENROUTER_API_KEY). Type "OpenRouter" already resolves to the OpenAI-compatible
// upstream in endpoint, so serving needs nothing new — the catalog is a
// discovered family, and the relay that carries it is the one ai already had.
func OpenRouterProvider() *Provider {
	return familyProvider("openrouter", "OpenRouter", "OPENROUTER_URL", "OPENROUTER_API_KEY")
}

// KaiName is the decision service's provider name — the one the decision routes
// (conf/models.yaml, provider kai) name.
const KaiName = "kai"

// KaiProvider is the decision service (KAI_URL / KAI_API_KEY): Kai, Hanzo's
// decision model, and the decision models it forwards. It is addressed the way a
// family is — deployment config, overridden by an admin row of its name — but it
// is not one: it answers POST /v1/decisions and nothing else, so nothing
// discovers a catalog from it or pipes a chat turn to it. In-cluster it takes no
// credential, so KAI_API_KEY is unset and no Authorization header is sent.
func KaiProvider() *Provider { return familyProvider(KaiName, "Kai", "KAI_URL", "KAI_API_KEY") }

// Capabilities reads an org's published capabilities as the decision service
// reads them on each of the org's decisions (X-Org-Capabilities): a JSON array,
// "[]" or "" for none.
type Capabilities func(ctx context.Context, org string) (string, error)

var capabilities atomic.Pointer[Capabilities]

// SetCapabilities binds the read the host holds: the org's published capabilities
// live in the host's train store, so ai asks whoever mounted it. nil unbinds it.
func SetCapabilities(f Capabilities) {
	if f == nil {
		capabilities.Store(nil)
		return
	}
	capabilities.Store(&f)
}

// OrgCapabilities is org's published capabilities, "" when the host bound no read.
func OrgCapabilities(ctx context.Context, org string) (string, error) {
	f := capabilities.Load()
	if f == nil {
		return "", nil
	}
	return (*f)(ctx, org)
}
