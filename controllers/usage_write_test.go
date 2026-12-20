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

package controllers

import (
	"context"
	"errors"
	"testing"
	"time"
)

// brisk is a write policy with waits short enough for a test.
var brisk = retryPolicy{attempts: 3, base: time.Millisecond, max: 2 * time.Millisecond}

func TestWriteUsageStopsAtTheFirstSuccess(t *testing.T) {
	calls := 0
	err := writeUsage(brisk, time.Second, func(context.Context) error {
		calls++
		return nil
	})
	if err != nil || calls != 1 {
		t.Fatalf("err %v after %d calls, want nil after 1", err, calls)
	}
}

// A store that answers on the third try has the row: the first two failures
// are not the write's outcome.
func TestWriteUsageTriesAgainAfterAFailure(t *testing.T) {
	calls := 0
	err := writeUsage(brisk, time.Second, func(context.Context) error {
		calls++
		if calls < 3 {
			return errors.New("store is slow")
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("err %v after %d calls, want nil after 3", err, calls)
	}
}

func TestWriteUsageGivesUpWithTheLastError(t *testing.T) {
	calls := 0
	last := errors.New("third")
	err := writeUsage(brisk, time.Second, func(context.Context) error {
		calls++
		if calls == 3 {
			return last
		}
		return errors.New("earlier")
	})
	if calls != 3 || !errors.Is(err, last) {
		t.Fatalf("err %v after %d calls, want the third error after 3", err, calls)
	}
}

// Each try has its own deadline, so a try that used all of its time leaves the
// next one a full budget instead of a context that is already done.
func TestWriteUsageGivesEachTryItsOwnDeadline(t *testing.T) {
	const each = 40 * time.Millisecond
	var left []time.Duration
	err := writeUsage(brisk, each, func(ctx context.Context) error {
		d, ok := ctx.Deadline()
		if !ok {
			t.Fatal("a try ran with no deadline")
		}
		left = append(left, time.Until(d))
		<-ctx.Done() // use the whole budget
		return ctx.Err()
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v, want the deadline", err)
	}
	if len(left) != brisk.attempts {
		t.Fatalf("%d tries, want %d", len(left), brisk.attempts)
	}
	for i, d := range left {
		if d < each/2 {
			t.Fatalf("try %d started with %v of %v left", i+1, d, each)
		}
	}
}

// The budget the write runs under is what this change is for: longer than a
// request would wait, and more than one try.
func TestUsageWriteBudget(t *testing.T) {
	if usageWriteTimeout < 20*time.Second {
		t.Fatalf("one try has %v; a slow store needs more than a request's budget", usageWriteTimeout)
	}
	if usageWrite.attempts < 2 {
		t.Fatalf("%d attempt(s); a store away for a moment needs a second", usageWrite.attempts)
	}
}
