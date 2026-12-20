// Copyright 2023-2025 Hanzo AI Inc. All Rights Reserved.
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
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/ai/log"
)

// BalanceLedgerTTL is how long a cached Commerce balance is considered fresh.
// It matches the router gate's cache window so both read one consistent clock.
const BalanceLedgerTTL = 30 * time.Second

// balanceBackendTimeout bounds a single distributed ledger operation so a
// stalled SQL/KV call fails closed cleanly rather than hanging the request.
const balanceBackendTimeout = 5 * time.Second

// BalanceLedgerBackend provides cross-replica atomic balance storage for
// BalanceLedger (shared PostgreSQL/SQL conditional UPDATE or Valkey/KV Lua).
// All Reserve / SettleNano operations MUST execute atomically on the shared
// backend so concurrent pods can never double-spend or overdraft an account.
type BalanceLedgerBackend interface {
	Name() string
	SetBalance(ctx context.Context, subject string, cents int64, now time.Time) error
	Snapshot(ctx context.Context, subject string, ttl time.Duration, now time.Time) (balance, reserved int64, fresh, known bool, err error)
	Available(ctx context.Context, subject string) (cents int64, known bool, err error)
	Reserve(ctx context.Context, subject string, estCents int64) (bool, error)
	ReserveIdempotent(ctx context.Context, subject, idempotencyKey string, estCents int64) (bool, error)
	SettleNano(ctx context.Context, subject string, estCents, actualNano int64) error
	EvictIdle(ctx context.Context, cutoff time.Time) error
}

// ledgerEntry is the per-subject in-pod billing state.
type ledgerEntry struct {
	balanceCents  int64     // last balance fetched from Commerce
	reservedCents int64     // sum of holds for in-flight requests
	fetchedAt     time.Time // when balanceCents was last set
	// spentNano is settled spend below a whole cent, not yet taken off
	// balanceCents. A call priced at a fraction of a cent is still spend: it counts
	// against what is available as the whole cent it has begun, and becomes one
	// once enough of them add up.
	spentNano int64
}

// nanoPerCent is how many nano-USD make one cent.
const nanoPerCent = 10_000_000

// available is balance less holds less the cent any sub-cent spend has begun.
func (e *ledgerEntry) available() int64 {
	return e.balanceCents - e.reservedCents - (e.spentNano+nanoPerCent-1)/nanoPerCent
}

// BalanceLedger is the source of truth for a billing subject's SPENDABLE
// balance: the last-known Commerce balance MINUS outstanding reservations for
// in-flight requests. The router balance gate reserves an estimated (upper-bound)
// cost before a paid request runs; the debit path settles the real cost after.
//
// When a distributed BalanceLedgerBackend (shared PostgreSQL/SQL atomic
// conditional UPDATE or Valkey/KV atomic Lua) is installed via SetBackend or
// InitBalanceLedger, all operations execute atomically against the shared store
// so multi-replica deployments (CLOUD_REPLICAS > 1) never double-spend. When no
// backend is attached, operations run in-pod under one mutex (single-replica only).
type BalanceLedger struct {
	mu      sync.Mutex
	entries map[string]*ledgerEntry
	holds   map[string]struct{}
	ttl     time.Duration
	backend BalanceLedgerBackend
}

// GlobalBalanceLedger is the process-wide singleton shared by the router gate
// (reserve / balance cache) and the controller debit path (settle).
//
// InitBalanceLedger attaches a distributed atomic backend (shared SQL or KV)
// during Bootstrap when available, enabling safe multi-replica operation
// (CLOUD_REPLICAS > 1). Without a shared backend, GlobalBalanceLedger stays
// in-pod memory and AssertReplicaSafety refuses to boot at CLOUD_REPLICAS > 1
// rather than double-spending across pods.
var GlobalBalanceLedger = NewBalanceLedger(BalanceLedgerTTL)

// SinglePodReplicaHint parses the CLOUD_REPLICAS deployment hint, the replica count
// the cloud chart injects into every pod it deploys (writers.replicasEnv). ok=false
// when the hint is unset or unparseable (the invariant is then logged, not enforced). A
// returned count > 1 means the in-pod ledger is unsafe and the process must refuse
// to start — the boot path (bootstrap.go) treats >1 as fatal.
func SinglePodReplicaHint() (count int, ok bool) {
	raw := strings.TrimSpace(os.Getenv("CLOUD_REPLICAS"))
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return n, true
}

// NewBalanceLedger creates an empty in-pod ledger with the given freshness TTL.
func NewBalanceLedger(ttl time.Duration) *BalanceLedger {
	return &BalanceLedger{
		entries: make(map[string]*ledgerEntry),
		holds:   make(map[string]struct{}),
		ttl:     ttl,
	}
}

// NewBalanceLedgerWithBackend creates a ledger backed by a shared distributed
// atomic backend (PostgreSQL/SQL or KV/Valkey).
func NewBalanceLedgerWithBackend(ttl time.Duration, backend BalanceLedgerBackend) *BalanceLedger {
	l := NewBalanceLedger(ttl)
	l.backend = backend
	return l
}

// SetBackend installs or clears the distributed atomic backend for l.
func (l *BalanceLedger) SetBackend(backend BalanceLedgerBackend) {
	l.mu.Lock()
	l.backend = backend
	l.mu.Unlock()
}

func (l *BalanceLedger) getBackend() BalanceLedgerBackend {
	l.mu.Lock()
	b := l.backend
	l.mu.Unlock()
	return b
}

// IsDistributed reports whether l is backed by a cross-replica atomic store.
func (l *BalanceLedger) IsDistributed() bool {
	return l.getBackend() != nil
}

// BackendName returns the active backend identifier ("sql:pgx", "kv", or "memory").
func (l *BalanceLedger) BackendName() string {
	if b := l.getBackend(); b != nil {
		return b.Name()
	}
	return "memory"
}

// SetBalance records a freshly-fetched Commerce balance for a subject and resets
// the freshness clock. Outstanding reservations are PRESERVED — a fresh read of
// the upstream balance does not cancel in-flight holds.
func (l *BalanceLedger) SetBalance(subject string, cents int64) {
	if subject == "" {
		return
	}
	if b := l.getBackend(); b != nil {
		ctx, cancel := context.WithTimeout(context.Background(), balanceBackendTimeout)
		defer cancel()
		if err := b.SetBalance(ctx, subject, cents, time.Now()); err != nil {
			log.Warning("balance_ledger(%s): SetBalance subject=%s failed: %v", b.Name(), subject, err)
		}
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[subject]
	if e == nil {
		e = &ledgerEntry{}
		l.entries[subject] = e
	}
	e.balanceCents = cents
	// A fresh balance has had every posted debit taken off it, the sub-cent ones
	// included, so the local remainder starts again.
	e.spentNano = 0
	e.fetchedAt = time.Now()
}

// Snapshot returns the cached balance, outstanding reservations, whether the
// cached balance is fresh (within TTL), and whether the subject is known.
func (l *BalanceLedger) Snapshot(subject string) (balance, reserved int64, fresh, known bool) {
	if b := l.getBackend(); b != nil {
		ctx, cancel := context.WithTimeout(context.Background(), balanceBackendTimeout)
		defer cancel()
		bal, res, fr, kn, err := b.Snapshot(ctx, subject, l.ttl, time.Now())
		if err != nil {
			log.Warning("balance_ledger(%s): Snapshot subject=%s failed: %v", b.Name(), subject, err)
			return 0, 0, false, false
		}
		return bal, res, fr, kn
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[subject]
	if e == nil {
		return 0, 0, false, false
	}
	return e.balanceCents, e.reservedCents, time.Since(e.fetchedAt) <= l.ttl, true
}

// Available returns balance - reserved for a subject, and whether the subject is
// known. A cold subject returns (0, false). If a distributed backend errors,
// Available fails closed by returning (0, true) so downstream gates deny spend.
func (l *BalanceLedger) Available(subject string) (cents int64, known bool) {
	if b := l.getBackend(); b != nil {
		ctx, cancel := context.WithTimeout(context.Background(), balanceBackendTimeout)
		defer cancel()
		avail, kn, err := b.Available(ctx, subject)
		if err != nil {
			log.Warning("balance_ledger(%s): Available subject=%s failed (fail-closed): %v", b.Name(), subject, err)
			return 0, true
		}
		return avail, kn
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[subject]
	if e == nil {
		return 0, false
	}
	return e.available(), true
}

// Reserve atomically holds estCents against the subject's available balance.
// It records the hold and returns true ONLY if the subject is known AND
// available (balance - reserved) >= estCents. A cold subject (no cached balance)
// cannot be reserved against — the caller must SetBalance first (fetch from
// Commerce), so the gate never reserves blind. estCents <= 0 holds nothing but
// still requires a known, non-overdrawn balance.
func (l *BalanceLedger) Reserve(subject string, estCents int64) bool {
	if estCents < 0 {
		estCents = 0
	}
	if b := l.getBackend(); b != nil {
		ctx, cancel := context.WithTimeout(context.Background(), balanceBackendTimeout)
		defer cancel()
		ok, err := b.Reserve(ctx, subject, estCents)
		if err != nil {
			log.Warning("balance_ledger(%s): Reserve subject=%s est=%d failed (fail-closed): %v", b.Name(), subject, estCents, err)
			return false
		}
		return ok
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[subject]
	if e == nil {
		return false
	}
	if e.available() < estCents {
		return false
	}
	e.reservedCents += estCents
	return true
}

// ReserveIdempotent atomically holds estCents against subject at most once for
// idempotencyKey. A retry with the same non-empty idempotencyKey returns true
// without reserving a second time. When idempotencyKey is empty it behaves
// identically to Reserve.
func (l *BalanceLedger) ReserveIdempotent(subject, idempotencyKey string, estCents int64) bool {
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if idempotencyKey == "" {
		return l.Reserve(subject, estCents)
	}
	if estCents < 0 {
		estCents = 0
	}
	if b := l.getBackend(); b != nil {
		ctx, cancel := context.WithTimeout(context.Background(), balanceBackendTimeout)
		defer cancel()
		ok, err := b.ReserveIdempotent(ctx, subject, idempotencyKey, estCents)
		if err != nil {
			log.Warning("balance_ledger(%s): ReserveIdempotent subject=%s key=%s est=%d failed (fail-closed): %v", b.Name(), subject, idempotencyKey, estCents, err)
			return false
		}
		return ok
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[subject]
	if e == nil {
		return false
	}
	hk := subject + "\x00" + idempotencyKey
	if _, seen := l.holds[hk]; seen {
		return true
	}
	if e.available() < estCents {
		return false
	}
	e.reservedCents += estCents
	l.holds[hk] = struct{}{}
	return true
}

// EvictIdle removes entries whose balance is older than maxIdle AND have no
// outstanding reservations, to bound memory. An entry with live holds is never
// evicted (that would lose an in-flight reservation).
func (l *BalanceLedger) EvictIdle(maxIdle time.Duration) {
	if b := l.getBackend(); b != nil {
		ctx, cancel := context.WithTimeout(context.Background(), balanceBackendTimeout)
		defer cancel()
		if err := b.EvictIdle(ctx, time.Now().Add(-maxIdle)); err != nil {
			log.Warning("balance_ledger(%s): EvictIdle failed: %v", b.Name(), err)
		}
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for k, e := range l.entries {
		if e.reservedCents == 0 && now.Sub(e.fetchedAt) > maxIdle {
			delete(l.entries, k)
		}
	}
}

// Settle releases a prior reservation of estCents and applies the actual spend
// locally (balance -= actualCents) so subsequent reads reflect it immediately,
// without waiting for the async Commerce refresh. Pass the SAME estCents used at
// Reserve time. actualCents may be 0 (a failed/empty request that still reserved).
// Reserved never goes below zero (defensive against a double-settle).
func (l *BalanceLedger) Settle(subject string, estCents, actualCents int64) {
	if actualCents < 0 {
		actualCents = 0
	}
	l.SettleNano(subject, estCents, actualCents*nanoPerCent)
}

// SettleNano is Settle with the actual spend in nano-USD, for a call priced below
// a cent. Whole cents come off the balance; the remainder is carried until it
// makes one, and counts against what is available meanwhile.
func (l *BalanceLedger) SettleNano(subject string, estCents, actualNano int64) {
	if estCents < 0 {
		estCents = 0
	}
	if actualNano < 0 {
		actualNano = 0
	}
	if b := l.getBackend(); b != nil {
		ctx, cancel := context.WithTimeout(context.Background(), balanceBackendTimeout)
		defer cancel()
		if err := b.SettleNano(ctx, subject, estCents, actualNano); err != nil {
			log.Warning("balance_ledger(%s): SettleNano subject=%s est=%d nano=%d failed: %v", b.Name(), subject, estCents, actualNano, err)
		}
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[subject]
	if e == nil {
		return
	}
	e.reservedCents -= estCents
	if e.reservedCents < 0 {
		e.reservedCents = 0
	}
	e.spentNano += actualNano
	whole := e.spentNano / nanoPerCent
	e.balanceCents -= whole
	e.spentNano -= whole * nanoPerCent
}
