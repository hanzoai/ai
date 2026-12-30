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

import "hanzo.ai/ai/upstream"

// newZapTransport returns the canonical Pure Native Zero-Copy Binary PQ ZAP
// RoundTripper (0x82/0x83/0x84 over Strict Pure-PQ mTLS 1.3: ML-KEM-1024 +
// FIPS 204 ML-DSA-65, NextProtos nil) reading HANZO_ZAP_TLS_{CERT,KEY,CA}.
func newZapTransport() *upstream.PurePQZAPTransport {
	return upstream.NewPurePQZAPTransportWithEnv(
		[]string{"HANZO_ZAP_TLS_CERT"},
		[]string{"HANZO_ZAP_TLS_KEY"},
		[]string{"HANZO_ZAP_TLS_CA"},
	)
}
