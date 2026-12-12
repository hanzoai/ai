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

package routers

import (
	"strings"

	"zap-proto.io/zip"

	"hanzo.ai/ai/controllers"
)

// RequestIDFilter answers every /v1 call under X-Request-Id: the caller's own when it
// is a printable token of at most 128 bytes, else a fresh UUID. It is set before the
// handler runs so a stream, a refusal and a panic's 500 all carry it, and the request
// header is rewritten to the same value so every layer below logs and forwards one id.
func RequestIDFilter(c *zip.Ctx) error {
	if !strings.HasPrefix(c.Path(), "/v1/") {
		return c.Continue()
	}
	rid := controllers.RequestID(c.Header("X-Request-Id"))
	c.Fiber().Request().Header.Set("X-Request-Id", rid)
	c.SetHeader("X-Request-Id", rid)
	return c.Continue()
}
