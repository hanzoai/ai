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

package routers

import (
	"strings"

	"github.com/hanzoai/ai/controllers"
	"github.com/zap-proto/zip"
)

// PlacementFilter reads the org's placement and what the request asks of it
// (controllers.Placing), ahead of every filter that reads the model or shows the
// request to a service: the Enso router's Kai question is held to it. It runs
// whether or not billing is configured.
func PlacementFilter(c *zip.Ctx) error {
	if !controllers.Placing(c) {
		return nil
	}
	return c.Continue()
}

// PlacementCheckFilter admits a call only if every place its model could reach is
// one the placement admits (controllers.Placed). It runs after the balance gate, so
// it holds the model the gate settled on — a tier the Enso router chose, or the
// model limited mode handed the call to — and a refusal here gives back what the
// gate took.
func PlacementCheckFilter(c *zip.Ctx) error {
	if !controllers.PlacedPath(c.Path()) || !controllers.PlacedMethod(c.Method(), c.Path()) {
		return c.Continue()
	}
	model := func() string {
		m := requestedModel(c)
		if m == "" {
			if s, ok := sessionModel(c.Method(), c.Path(), c.Header("Authorization")); ok {
				m = s
			} else if strings.EqualFold(strings.TrimRight(c.Path(), "/"), "/v1/voice/session") {
				m = "zen-voice-mini"
			}
		}
		if controllers.DecisionPath(c.Path()) {
			m = controllers.DecisionAs(m)
		}
		return m
	}
	if !controllers.Placed(c, model) {
		return nil
	}
	return c.Continue()
}
