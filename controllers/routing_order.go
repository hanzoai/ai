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

package controllers

// routing_order.go — the tier order as part of the Enso routing catalog.
//
// The order the kinds of rung are asked in (ours, free, premium: kinds.go) is the one
// thing about serving a catalog the family does not hold: ai sends it with each request
// (X-Hanzo-Classes). It travels in the catalog a SuperAdmin edits as the top-level
// `order`, so one document, one path and one version history carry it:
//
//	read    /v1/ai/router/catalog answers the family's catalog with the order in force
//	        (DefaultOrder before the first version).
//	apply   the order is split off before the family is asked to take the catalog, and
//	        recorded in the version with the rest; an edit that names none keeps the
//	        order in force.
//	serve   each replica puts the newest version's order in force at boot and on each
//	        object.RoutingChanged, like the rest of the version (routing.go).
//
// The family's own file never carries it: a version's sum and a deployment's digest are
// those of the catalog less its order (`bare`, `splitOrder`).

import (
	"encoding/json"
	"fmt"
	"slices"

	"hanzo.ai/ai/object"
)

// orderedFamilies are the families whose service walks a request's rungs by the kinds
// it carries: the engine serving Enso. Zen's chains are its rungs in the order written.
var orderedFamilies = map[string]bool{"enso": true}

const orderKey = "order"

// splitOrder is catalog less its order, and the order it names (nil when it names none).
// A family that takes no order refuses a catalog that names one.
func splitOrder(family string, catalog []byte) ([]byte, []string, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(catalog, &doc); err != nil {
		return nil, nil, fmt.Errorf("catalog is not a JSON object: %w", err)
	}
	raw, named := doc[orderKey]
	if !named {
		return catalog, nil, nil
	}
	if !orderedFamilies[family] {
		return nil, nil, fmt.Errorf("%s has no tier order: its chains are its rungs in the order written", family)
	}
	var order []string
	if err := json.Unmarshal(raw, &order); err != nil {
		return nil, nil, fmt.Errorf("order must be a list of kinds: %w", err)
	}
	if err := validOrder(order); err != nil {
		return nil, nil, err
	}
	delete(doc, orderKey)
	out, err := json.Marshal(doc)
	return out, order, err
}

// withOrder is catalog with order as its top-level `order`.
func withOrder(catalog []byte, order []string) []byte {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(catalog, &doc); err != nil || doc == nil {
		return catalog
	}
	raw, _ := json.Marshal(order)
	doc[orderKey] = raw
	out, err := json.Marshal(doc)
	if err != nil {
		return catalog
	}
	return out
}

// orderOf is the order a stored catalog names, DefaultOrder when it names none.
func orderOf(catalog string) []string {
	var doc struct {
		Order []string `json:"order"`
	}
	if json.Unmarshal([]byte(catalog), &doc) == nil && validOrder(doc.Order) == nil {
		return doc.Order
	}
	return slices.Clone(DefaultOrder)
}

// currentOrder is the order of family's newest version: what every replica serves,
// DefaultOrder before the first.
func currentOrder(family string) []string {
	if v, _ := object.LatestRoutingVersion(family); v != nil {
		return orderOf(v.Catalog)
	}
	return slices.Clone(DefaultOrder)
}

// adoptOrder puts the order of family's newest version in force, where the family is one
// the engine orders by kinds.
func adoptOrder(family string, newest *object.RoutingVersion) {
	if orderedFamilies[family] && newest != nil {
		_ = setTierOrder(orderOf(newest.Catalog)) // orderOf answers a valid order or the default
	}
}

// rollbackOrder is an older version's catalog as it is applied again: a version made
// before the order was data names none, and applying it again serves the default order,
// as serving it then did.
func rollbackOrder(family, catalog string) json.RawMessage {
	if !orderedFamilies[family] {
		return json.RawMessage(catalog)
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal([]byte(catalog), &doc) != nil {
		return json.RawMessage(catalog)
	}
	if _, named := doc[orderKey]; named {
		return json.RawMessage(catalog)
	}
	return withOrder([]byte(catalog), DefaultOrder)
}

// withCurrentOrder is a family's canonical catalog as the page edits it: the order in
// force beside what the family serves.
func withCurrentOrder(family, canonical string) string {
	if !orderedFamilies[family] {
		return canonical
	}
	out, err := canonicalJSON(withOrder([]byte(canonical), currentOrder(family)))
	if err != nil {
		return canonical
	}
	return out
}

// edited is an edit as it will stand once applied, in canonical form: what the family
// is to serve, with the edit's own order, else the order in force.
func edited(family string, served []byte, order []string) string {
	if orderedFamilies[family] {
		if order == nil {
			order = currentOrder(family)
		}
		served = withOrder(served, order)
	}
	out, err := canonicalJSON(served)
	if err != nil {
		return string(served)
	}
	return out
}
