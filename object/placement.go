// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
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
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"hanzo.ai/ai/log"
	"hanzo.ai/ai/placement"
	"hanzo.ai/ai/util"
	"hanzo.ai/dbx"
)

// PlacementPolicy is an organization's placement (package placement), one row an
// org. It is its own table, not a column of OrgSettings, so the one handler that
// validates a policy (controllers' placement.go) is the one thing that writes it:
// the generic settings PATCH merges arbitrary JSON into its row.
type PlacementPolicy struct {
	Owner       string `db:"pk" json:"owner"`
	Policy      string `json:"policy"` // placement.Policy.Canonical
	Digest      string `json:"digest"` // placement.Policy.Digest
	UpdatedTime string `json:"updatedTime"`
	UpdatedBy   string `json:"updatedBy"` // the principal that wrote it
}

// PlacementReceipt is one placement decision: what a call of an org outside cloud
// was admitted to reach, or refused, and why, under which policy. It holds no
// prompt, no content and no credential — the model, the provider, the endpoint's
// origin and the reason, and what the call cost once it settled.
type PlacementReceipt struct {
	Id          string `db:"pk" json:"id"`
	Owner       string `json:"owner"` // the org
	CreatedTime string `json:"createdTime"`
	RequestId   string `json:"requestId"`
	Mode        string `json:"mode"`
	Digest      string `json:"digest"` // the policy decided under
	Workload    string `json:"workload"`
	DataClass   string `json:"dataClass"`
	Model       string `json:"model"`
	// Decision is "allowed", "refused", or "violation": an answer that came from an
	// arm the policy refuses, which the family served although its route as read held
	// none. A violation is said after the fact; its data has left.
	Decision string `json:"decision"`
	Reason   string `json:"reason"` // the first refused target's placement.Verdict.Reason, else "admitted"
	// Targets is every place the call's data could reach, as JSON: provider, origin,
	// hop, the verdict's reason and the grant that admitted it.
	Targets string `json:"targets"`
	// Served and Vendor are the arm that answered and the provider whose account ran
	// it, once the call settled; CostNano is what it cost the platform upstream where
	// known (Costed), BilledNano what it billed.
	Settled    bool   `json:"settled"`
	Served     string `json:"served"`
	Vendor     string `json:"vendor"`
	Costed     bool   `json:"costed"`
	CostNano   int64  `json:"costNano"`
	BilledNano int64  `json:"billedNano"`
}

const placementCacheKind = "placement"

type placementEntry struct {
	p  placement.Policy
	at time.Time
}

var (
	placementMu    sync.RWMutex
	placementCache = map[string]placementEntry{}
)

// invalidatePlacementLocal drops this pod's cached policy for org, or every
// cached policy when org is empty; a received broadcast does the same on sibling
// pods without evicting unrelated orgs.
func invalidatePlacementLocal(org string) {
	placementMu.Lock()
	if org == "" {
		placementCache = map[string]placementEntry{}
	} else {
		delete(placementCache, org)
	}
	placementMu.Unlock()
}

// ProviderOwnerByKey returns the owning org of a vendor/provider API key stored
// in the provider table, or "" when no row matches or no store is configured.
func ProviderOwnerByKey(key string) (string, error) {
	if key == "" || adapter == nil || adapter.db == nil {
		return "", nil
	}
	p, err := GetProviderByProviderKey(key, "")
	if err != nil {
		return "", err
	}
	if p == nil {
		return "", nil
	}
	return strings.TrimSpace(p.Owner), nil
}

// PlacementOf is org's placement, cloud when it has none. It is read through a
// cache of orgSettingsCacheTTL, flushed at once on the writing pod and over the
// cache bus on the rest, so a revoked grant stops admitting within that window
// fleet-wide and at once where it was written. An error is a store that could not
// be read, which callers outside cloud answer by refusing: a policy nobody can read
// admits nothing.
func PlacementOf(org string) (placement.Policy, error) {
	if org == "" || adapter == nil || adapter.db == nil {
		return placement.Policy{Mode: placement.Cloud}, nil
	}
	placementMu.RLock()
	e, ok := placementCache[org]
	placementMu.RUnlock()
	if ok && time.Since(e.at) < orgSettingsCacheTTL {
		return e.p, nil
	}
	row := PlacementPolicy{Owner: org}
	found, err := getOne(adapter.db, "placement_policy", &row, dbx.HashExp{"owner": org})
	if err != nil {
		// A read that fails keeps the last policy read for org, however old: a store
		// blip neither refuses an org known to be cloud nor opens one known to be
		// placed. Never read, it is an error, which outside cloud admits nothing.
		if ok {
			log.Warn("placement: read %s failed, keeping the policy last read: %v", org, err)
			return e.p, nil
		}
		return placement.Policy{}, fmt.Errorf("placement: read %s: %w", org, err)
	}
	p := placement.Policy{Mode: placement.Cloud}
	if found {
		if p, err = placement.Parse([]byte(row.Policy)); err != nil {
			return placement.Policy{}, err
		}
	}
	placementMu.Lock()
	placementCache[org] = placementEntry{p: p, at: time.Now()}
	placementMu.Unlock()
	return p, nil
}

// SetPlacement stores org's placement, normalised, and flushes every pod's cache.
// A cloud policy with nothing listed deletes the row.
func SetPlacement(org, by string, p placement.Policy) (placement.Policy, error) {
	if adapter == nil || adapter.db == nil {
		return placement.Policy{}, fmt.Errorf("placement: no store")
	}
	n, err := p.Normal()
	if err != nil {
		return placement.Policy{}, err
	}
	canon, err := n.Canonical()
	if err != nil {
		return placement.Policy{}, err
	}
	defer func() {
		invalidatePlacementLocal(org)
		broadcastInvalidate(placementCacheKind + ":" + org)
	}()
	if n.Mode == placement.Cloud && len(n.Endpoints) == 0 && len(n.Grants) == 0 {
		if _, err := deleteByPK(adapter.db, "placement_policy", dbx.HashExp{"owner": org}); err != nil {
			return placement.Policy{}, err
		}
		return n, nil
	}
	row := PlacementPolicy{Owner: org, Policy: string(canon), Digest: n.Digest(), UpdatedTime: util.GetCurrentTime(), UpdatedBy: by}
	err = adapter.db.Transactional(func(tx *dbx.Tx) error {
		if _, err := tx.Delete("placement_policy", dbx.HashExp{"owner": org}).Execute(); err != nil {
			return err
		}
		return tx.Model(&row).Insert()
	})
	if err != nil {
		return placement.Policy{}, err
	}
	return n, nil
}

// AddPlacementReceipt files one decision. A receipt that cannot be filed is an
// error the caller refuses on: outside cloud, no call is made that the audit trail
// does not hold.
func AddPlacementReceipt(r *PlacementReceipt) error {
	if adapter == nil || adapter.db == nil {
		return fmt.Errorf("placement: no store for receipts")
	}
	if r.Id == "" {
		r.Id = uuid.NewString()
	}
	if r.CreatedTime == "" {
		r.CreatedTime = time.Now().UTC().Format(StampTime)
	}
	return insertRow(adapter.db, r)
}

// SettlePlacement writes what the call a receipt admitted cost and which arm
// answered it onto that receipt. cost is nil where the platform's cost is unknown.
func SettlePlacement(id string, cost *int64, billedNano int64, served, vendor string) error {
	if adapter == nil || adapter.db == nil || id == "" {
		return nil
	}
	cols := dbx.Params{"settled": true, "billed_nano": billedNano, "served": served, "vendor": vendor, "costed": cost != nil}
	if cost != nil {
		cols["cost_nano"] = *cost
	}
	_, err := updateCols(adapter.db, "placement_receipt", dbx.HashExp{"id": id}, cols)
	return err
}

// PlacementReceipts is org's receipts, newest first, at most limit (1..1000): only
// the receipt or the request requestID names, when it is set.
func PlacementReceipts(org, requestID string, limit int) ([]*PlacementReceipt, error) {
	if adapter == nil || adapter.db == nil {
		return nil, nil
	}
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	var where dbx.Expression = dbx.HashExp{"owner": org}
	if requestID != "" {
		where = dbx.And(where, dbx.Or(dbx.HashExp{"id": requestID}, dbx.HashExp{"request_id": requestID}))
	}
	out := []*PlacementReceipt{}
	err := adapter.db.Select().From("placement_receipt").Where(where).OrderBy("created_time DESC").Limit(int64(limit)).All(&out)
	return out, err
}
