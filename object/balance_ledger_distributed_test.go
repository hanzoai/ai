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
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	kv "github.com/hanzokv/go/v9"
	"hanzo.ai/dbx"
)

func openSharedSQLiteReplicaDB(t *testing.T, dbPath string) *dbx.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)", dbPath)
	db, err := dbx.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open sqlite replica db: %v", err)
	}
	// Limit each simulated replica's local connection pool to avoid SQLite
	// intra-process lock contention while still exercising real multi-handle SQL.
	db.DB().SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestDistributedKVBalanceLedger_MultiReplicaZeroOverdraft simulates 3
// independent cloud-api replicas racing on the exact same account balance over
// shared Hanzo KV (Valkey) atomic Lua scripts and proves strictly zero
// overdraft / double-spend and exact final balance.
func TestDistributedKVBalanceLedger_MultiReplicaZeroOverdraft(t *testing.T) {
	mr := miniredis.RunT(t)

	const (
		replicas       = 3
		perReplicaReqs = 100
		initialBalance = int64(1000)
		reqCost        = int64(10) // exactly 100 requests may succeed across all 3 replicas
	)

	ledgers := make([]*BalanceLedger, replicas)
	for i := range replicas {
		cli := kv.NewClient(&kv.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = cli.Close() })
		ledgers[i] = NewBalanceLedgerWithBackend(BalanceLedgerTTL, NewKVBalanceLedgerBackend(cli))
	}

	ledgers[0].SetBalance("acct-kv-race", initialBalance)

	start := make(chan struct{})
	var granted atomic.Int64
	var wg sync.WaitGroup
	for r := range replicas {
		ledger := ledgers[r]
		for range perReplicaReqs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if ledger.Reserve("acct-kv-race", reqCost) {
					granted.Add(1)
					ledger.Settle("acct-kv-race", reqCost, reqCost)
				}
			}()
		}
	}
	close(start)
	wg.Wait()

	gotGranted := granted.Load()
	if gotGranted != initialBalance/reqCost {
		t.Fatalf("kv multi-replica granted=%d, want exact %d (overdraft/under-grant detected)", gotGranted, initialBalance/reqCost)
	}
	for i, l := range ledgers {
		bal, res, _, known := l.Snapshot("acct-kv-race")
		if !known {
			t.Fatalf("replica %d: subject unexpectedly unknown", i)
		}
		if bal != 0 || res != 0 {
			t.Fatalf("replica %d: final bal=%d reserved=%d, want 0/0", i, bal, res)
		}
		if l.Reserve("acct-kv-race", 1) {
			t.Fatalf("replica %d: post-drain reserve must fail", i)
		}
	}
}

// TestDistributedSQLBalanceLedger_MultiReplicaZeroOverdraft simulates 3
// independent cloud-api replicas racing on the exact same account balance via
// shared SQL atomic conditional UPDATEs and proves strictly zero overdraft /
// double-spend and exact final balance.
func TestDistributedSQLBalanceLedger_MultiReplicaZeroOverdraft(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "shared_balance_ledger.db")

	initDB := openSharedSQLiteReplicaDB(t, dbPath)
	if err := ensureBalanceLedgerSchema(initDB); err != nil {
		t.Fatalf("ensureBalanceLedgerSchema: %v", err)
	}

	const (
		replicas       = 3
		perReplicaReqs = 60
		initialBalance = int64(1000)
		reqCost        = int64(10) // exactly 100 requests may succeed across all 3 replicas
	)

	ledgers := make([]*BalanceLedger, replicas)
	for i := range replicas {
		rdb := openSharedSQLiteReplicaDB(t, dbPath)
		ledgers[i] = NewBalanceLedgerWithBackend(BalanceLedgerTTL, NewSQLBalanceLedgerBackend(rdb, "sqlite"))
	}

	ledgers[0].SetBalance("acct-sql-race", initialBalance)

	start := make(chan struct{})
	var granted atomic.Int64
	var wg sync.WaitGroup
	for r := range replicas {
		ledger := ledgers[r]
		for range perReplicaReqs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if ledger.Reserve("acct-sql-race", reqCost) {
					granted.Add(1)
					ledger.Settle("acct-sql-race", reqCost, reqCost)
				}
			}()
		}
	}
	close(start)
	wg.Wait()

	gotGranted := granted.Load()
	if gotGranted != initialBalance/reqCost {
		t.Fatalf("sql multi-replica granted=%d, want exact %d (overdraft/under-grant detected)", gotGranted, initialBalance/reqCost)
	}
	for i, l := range ledgers {
		bal, res, _, known := l.Snapshot("acct-sql-race")
		if !known {
			t.Fatalf("replica %d: subject unexpectedly unknown", i)
		}
		if bal != 0 || res != 0 {
			t.Fatalf("replica %d: final bal=%d reserved=%d, want 0/0", i, bal, res)
		}
		if l.Reserve("acct-sql-race", 1) {
			t.Fatalf("replica %d: post-drain reserve must fail", i)
		}
	}
}

// TestDistributedBalanceLedger_Semantics verifies parity between KV and SQL
// backends for cold subjects, reservation preservation across SetBalance,
// sub-cent SettleNano accumulation, ReserveIdempotent deduplication, and
// EvictIdle hold safety.
func TestDistributedBalanceLedger_Semantics(t *testing.T) {
	makeKV := func(t *testing.T) (*BalanceLedger, *BalanceLedger) {
		mr := miniredis.RunT(t)
		c1 := kv.NewClient(&kv.Options{Addr: mr.Addr()})
		c2 := kv.NewClient(&kv.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
		return NewBalanceLedgerWithBackend(BalanceLedgerTTL, NewKVBalanceLedgerBackend(c1)),
			NewBalanceLedgerWithBackend(BalanceLedgerTTL, NewKVBalanceLedgerBackend(c2))
	}

	makeSQL := func(t *testing.T) (*BalanceLedger, *BalanceLedger) {
		dbPath := filepath.Join(t.TempDir(), "semantics.db")
		d1 := openSharedSQLiteReplicaDB(t, dbPath)
		if err := ensureBalanceLedgerSchema(d1); err != nil {
			t.Fatalf("ensureBalanceLedgerSchema: %v", err)
		}
		d2 := openSharedSQLiteReplicaDB(t, dbPath)
		return NewBalanceLedgerWithBackend(BalanceLedgerTTL, NewSQLBalanceLedgerBackend(d1, "sqlite")),
			NewBalanceLedgerWithBackend(BalanceLedgerTTL, NewSQLBalanceLedgerBackend(d2, "sqlite"))
	}

	for _, tc := range []struct {
		name string
		mk   func(*testing.T) (*BalanceLedger, *BalanceLedger)
	}{
		{"kv", makeKV},
		{"sql", makeSQL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r1, r2 := tc.mk(t)

			// Cold subject cannot reserve.
			if r1.Reserve("cold", 1) {
				t.Fatal("cold subject must not reserve")
			}
			if _, known := r2.Available("cold"); known {
				t.Fatal("cold subject must be unknown")
			}

			// SetBalance on r1 visible on r2; reserve on r2 preserved across SetBalance on r1.
			r1.SetBalance("acme", 100)
			if !r2.Reserve("acme", 40) {
				t.Fatal("reserve 40 on r2 must pass")
			}
			r1.SetBalance("acme", 120)
			bal, res, fresh, known := r2.Snapshot("acme")
			if !known || !fresh || bal != 120 || res != 40 {
				t.Fatalf("snapshot=(%d,%d,%v,%v), want (120,40,true,true)", bal, res, fresh, known)
			}

			// Sub-cent SettleNano: release 40 hold, spend 12,000,000 nano (1.2 cents).
			// Whole 1 cent deducted => bal=119, spentNano=2,000,000 => avail=118.
			r1.SettleNano("acme", 40, 12_000_000)
			if avail, known := r2.Available("acme"); !known || avail != 118 {
				t.Fatalf("avail after 1.2c settle=%d (known=%v), want 118", avail, known)
			}

			// ReserveIdempotent: duplicate key across replicas reserves once only.
			if !r1.ReserveIdempotent("acme", "idem-1", 50) {
				t.Fatal("first idempotent reserve must pass")
			}
			if !r2.ReserveIdempotent("acme", "idem-1", 50) {
				t.Fatal("replayed idempotent reserve must return true")
			}
			if _, res, _, _ := r1.Snapshot("acme"); res != 50 {
				t.Fatalf("reserved after idempotent replay=%d, want 50", res)
			}
			// Insufficient funds with new key fails and does not poison key.
			if r1.ReserveIdempotent("acme", "idem-too-big", 100) {
				t.Fatal("reserve exceeding available must fail")
			}
			if r2.ReserveIdempotent("acme", "idem-too-big", 100) {
				t.Fatal("retry of failed reserve must still fail (hold not persisted)")
			}

			// EvictIdle must NOT evict subject with active hold.
			r1.EvictIdle(-time.Second)
			if _, known := r2.Available("acme"); !known {
				t.Fatal("subject with active reservation must not be evicted")
			}

			// Release hold; now idle subject IS evicted when older than maxIdle.
			r2.Settle("acme", 50, 0)
			r1.EvictIdle(-time.Second)
			if _, known := r2.Available("acme"); known {
				t.Fatal("idle subject past maxIdle must be evicted")
			}
		})
	}
}

// TestDistributedBalanceLedger_FailClosedOnBackendError verifies that a downed
// distributed backend NEVER allows spend (strict fail-closed).
func TestDistributedBalanceLedger_FailClosedOnBackendError(t *testing.T) {
	mr := miniredis.RunT(t)
	cli := kv.NewClient(&kv.Options{Addr: mr.Addr(), MaxRetries: 0})
	t.Cleanup(func() { _ = cli.Close() })

	l := NewBalanceLedgerWithBackend(BalanceLedgerTTL, NewKVBalanceLedgerBackend(cli))
	l.SetBalance("acme", 500)
	if !l.Reserve("acme", 10) {
		t.Fatal("baseline reserve must succeed before outage")
	}

	mr.Close()

	if l.Reserve("acme", 10) {
		t.Fatal("Reserve must fail closed when backend is unreachable")
	}
	if l.ReserveIdempotent("acme", "k1", 10) {
		t.Fatal("ReserveIdempotent must fail closed when backend is unreachable")
	}
	avail, known := l.Available("acme")
	if !known || avail != 0 {
		t.Fatalf("Available on backend error=(%d,%v), want (0,true) for fail-closed gating", avail, known)
	}
}

// TestInitBalanceLedgerAndReplicaSafetyGuard verifies that CLOUD_REPLICAS > 1:
//   - FAILS CLOSED when only in-memory or SQLite is configured;
//   - SUCCEEDS cleanly when KV_URL or a shared SQL driver (pgx/postgres) is active.
func TestInitBalanceLedgerAndReplicaSafetyGuard(t *testing.T) {
	prevAdapter := adapter
	prevBackend := GlobalBalanceLedger.getBackend()
	t.Cleanup(func() {
		adapter = prevAdapter
		GlobalBalanceLedger.SetBackend(prevBackend)
	})

	t.Run("replicas_3_memory_fails_closed", func(t *testing.T) {
		adapter = nil
		t.Setenv("KV_URL", "")
		t.Setenv("CLOUD_REPLICAS", "3")

		if name := InitBalanceLedger(); name != "memory" {
			t.Fatalf("backend=%q, want memory", name)
		}
		if GlobalBalanceLedger.IsDistributed() {
			t.Fatal("memory ledger must not report IsDistributed=true")
		}
		if err := AssertReplicaSafety(); err == nil {
			t.Fatal("CLOUD_REPLICAS=3 with memory ledger must fail closed")
		}
	})

	t.Run("replicas_3_sqlite_fails_closed", func(t *testing.T) {
		db, err := dbx.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		adapter = &Adapter{driverName: "sqlite", db: db}
		t.Setenv("KV_URL", "")
		t.Setenv("CLOUD_REPLICAS", "3")

		if name := InitBalanceLedger(); name != "memory" {
			t.Fatalf("sqlite must not qualify as shared distributed backend, got %q", name)
		}
		if err := AssertReplicaSafety(); err == nil {
			t.Fatal("CLOUD_REPLICAS=3 with sqlite-only adapter must fail closed")
		}
	})

	t.Run("replicas_3_kv_unblocked", func(t *testing.T) {
		mr := miniredis.RunT(t)
		adapter = nil
		t.Setenv("KV_URL", "kv://"+mr.Addr())
		t.Setenv("CLOUD_REPLICAS", "3")

		if name := InitBalanceLedger(); name != "kv" {
			t.Fatalf("backend=%q, want kv", name)
		}
		if !GlobalBalanceLedger.IsDistributed() {
			t.Fatal("kv ledger must report IsDistributed=true")
		}
		if err := AssertReplicaSafety(); err != nil {
			t.Fatalf("CLOUD_REPLICAS=3 with KV_URL must pass guard, got: %v", err)
		}
	})

	t.Run("replicas_3_shared_sql_driver_unblocked", func(t *testing.T) {
		// Exercise the shared SQL detection path with an in-memory SQLite handle
		// tagged as pgx (same standard-SQL DDL/upsert syntax as PostgreSQL).
		db, err := dbx.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		adapter = &Adapter{driverName: "pgx", db: db}
		t.Setenv("KV_URL", "")
		t.Setenv("CLOUD_REPLICAS", "3")

		if name := InitBalanceLedger(); name != "sql:pgx" {
			t.Fatalf("backend=%q, want sql:pgx", name)
		}
		if !GlobalBalanceLedger.IsDistributed() {
			t.Fatal("sql:pgx ledger must report IsDistributed=true")
		}
		if err := AssertReplicaSafety(); err != nil {
			t.Fatalf("CLOUD_REPLICAS=3 with shared SQL must pass guard, got: %v", err)
		}
	})

	t.Run("replicas_1_memory_allowed", func(t *testing.T) {
		adapter = nil
		t.Setenv("KV_URL", "")
		t.Setenv("CLOUD_REPLICAS", "1")

		InitBalanceLedger()
		if err := AssertReplicaSafety(); err != nil {
			t.Fatalf("CLOUD_REPLICAS=1 with memory ledger must be allowed, got: %v", err)
		}
	})
}
