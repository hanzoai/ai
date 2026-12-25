// Copyright 2026 Hanzo AI, Inc.
// SPDX-License-Identifier: MIT OR Apache-2.0

package object

import (
	"sync/atomic"

	"zap-proto.io/zip"
)

// unchecked is the host's word that a request's credential could not be checked.
var unchecked atomic.Pointer[func(*zip.Ctx) bool]

// SetUnchecked installs the host's verdict (SetSuper's pattern): that its
// identity boundary asked about the credential c presents and got no answer.
// This module then asks no second time. With no host there is no verdict.
func SetUnchecked(f func(*zip.Ctx) bool) {
	if f == nil {
		unchecked.Store(nil)
		return
	}
	unchecked.Store(&f)
}

// Unchecked is the host's verdict on c, false when no host stated one.
func Unchecked(c *zip.Ctx) bool {
	f := unchecked.Load()
	return c != nil && f != nil && (*f)(c)
}
