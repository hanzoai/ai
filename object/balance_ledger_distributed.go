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
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	kv "github.com/hanzokv/go/v9"
	"hanzo.ai/ai/log"
	"hanzo.ai/dbx"
)

const (
	balanceLedgerTable     = "balance_ledger_row"
	balanceLedgerHoldTable = "balance_ledger_hold_row"
)

// BalanceLedgerRow is the shared SQL table (balance_ledger_row) backing
// multi-replica atomic balance reservations across cloud-api pods. Registered
// in SyncSchema.
type BalanceLedgerRow struct {
	Subject       string `db:"pk" json:"subject"`
	BalanceCents  int64  `json:"balance_cents"`
	ReservedCents int64  `json:"reserved_cents"`
	SpentNano     int64  `json:"spent_nano"`
	FetchedAtNs   int64  `json:"fetched_at_ns"`
}

// BalanceLedgerHoldRow is the shared SQL table (balance_ledger_hold_row)
// recording idempotency keys for ReserveIdempotent so retried reservations
// never double-reserve across pods.
type BalanceLedgerHoldRow struct {
	HoldKey     string `db:"pk" json:"hold_key"`
	Subject     string `json:"subject"`
	EstCents    int64  `json:"est_cents"`
	CreatedAtNs int64  `json:"created_at_ns"`
}

// IsSharedSQLDriver reports whether driverName identifies a shared network SQL
// engine safe for multi-replica atomic reservations (PostgreSQL, MySQL, MSSQL).
// Embedded single-pod engines (sqlite, sqlite3, empty) return false so a
// multi-replica boot still fails closed unless KV_URL is configured.
func IsSharedSQLDriver(driverName string) bool {
	switch strings.ToLower(strings.TrimSpace(driverName)) {
	case "postgres", "pgx", "pgx/v5", "mysql", "mssql":
		return true
	default:
		return false
	}
}

// InitBalanceLedger configures GlobalBalanceLedger with the best available
// distributed atomic backend during Bootstrap:
//  1. Shared network SQL (PostgreSQL/pgx/MySQL via object.adapter) using atomic
//     conditional UPDATE ... WHERE available >= estCents.
//  2. Shared Hanzo KV / Valkey (KV_URL) using atomic Lua scripts.
//  3. Otherwise leaves GlobalBalanceLedger in single-pod in-memory mode.
//
// Returns the active backend name ("sql:<driver>", "kv", or "memory").
func InitBalanceLedger() string {
	if adapter != nil && adapter.db != nil && IsSharedSQLDriver(adapter.driverName) {
		if err := ensureBalanceLedgerSchema(adapter.db); err != nil {
			log.Warning("balance ledger: schema sync failed on %s (%v); checking KV fallback", adapter.driverName, err)
		} else {
			b := NewSQLBalanceLedgerBackend(adapter.db, adapter.driverName)
			GlobalBalanceLedger.SetBackend(b)
			return b.Name()
		}
	}

	if rawURL := strings.TrimSpace(os.Getenv("KV_URL")); rawURL != "" {
		opts, err := kv.ParseURL(rawURL)
		if err != nil {
			log.Error("balance ledger: invalid KV_URL, staying on in-pod ledger: %v", err)
		} else {
			b := NewKVBalanceLedgerBackend(kv.NewClient(opts))
			GlobalBalanceLedger.SetBackend(b)
			return b.Name()
		}
	}

	GlobalBalanceLedger.SetBackend(nil)
	return "memory"
}

// AssertReplicaSafety enforces the fail-closed multi-replica safety invariant:
// CLOUD_REPLICAS > 1 is permitted ONLY when GlobalBalanceLedger has an active
// distributed atomic backend. Returns nil when safe, or a descriptive error
// when CLOUD_REPLICAS > 1 would run with an unsafe in-pod memory ledger.
func AssertReplicaSafety() error {
	n, ok := SinglePodReplicaHint()
	if !ok || n <= 1 {
		return nil
	}
	if GlobalBalanceLedger.IsDistributed() {
		return nil
	}
	return fmt.Errorf("cloud-api: in-pod balance ledger requires a single replica (CLOUD_REPLICAS=%d; configure PostgreSQL/shared SQL or KV_URL for distributed atomic reserve)", n)
}

func ensureBalanceLedgerSchema(db *dbx.DB) error {
	if err := syncModel(db, &BalanceLedgerRow{}); err != nil {
		return err
	}
	return syncModel(db, &BalanceLedgerHoldRow{})
}

// ── Shared SQL atomic backend ────────────────────────────────────────────────

// SQLBalanceLedgerBackend executes BalanceLedger operations atomically against
// a shared SQL database (PostgreSQL/pgx, MySQL, or SQLite in tests).
//
// Reserve executes as a single atomic conditional UPDATE:
//
//	UPDATE balance_ledger
//	   SET reserved_cents = reserved_cents + est
//	 WHERE subject = ?
//	   AND (balance_cents - reserved_cents - ((spent_nano + 9999999) / 10000000)) >= est
//
// Concurrent pods racing on the same subject are serialized by the database's
// row lock, making double-spend and negative balances impossible.
type SQLBalanceLedgerBackend struct {
	db         *dbx.DB
	driverName string
}

// NewSQLBalanceLedgerBackend creates a distributed SQL balance ledger backend.
func NewSQLBalanceLedgerBackend(db *dbx.DB, driverName string) *SQLBalanceLedgerBackend {
	return &SQLBalanceLedgerBackend{
		db:         db,
		driverName: strings.ToLower(strings.TrimSpace(driverName)),
	}
}

func (b *SQLBalanceLedgerBackend) Name() string {
	if b.driverName == "" {
		return "sql"
	}
	return "sql:" + b.driverName
}

func (b *SQLBalanceLedgerBackend) isMySQL() bool {
	return b.driverName == "mysql"
}

func (b *SQLBalanceLedgerBackend) SetBalance(ctx context.Context, subject string, cents int64, now time.Time) error {
	var q string
	if b.isMySQL() {
		q = `INSERT INTO ` + balanceLedgerTable + ` (subject, balance_cents, reserved_cents, spent_nano, fetched_at_ns)
VALUES ({:subject}, {:balance}, 0, 0, {:fetched})
ON DUPLICATE KEY UPDATE
  balance_cents = VALUES(balance_cents),
  spent_nano    = 0,
  fetched_at_ns = VALUES(fetched_at_ns)`
	} else {
		q = `INSERT INTO ` + balanceLedgerTable + ` (subject, balance_cents, reserved_cents, spent_nano, fetched_at_ns)
VALUES ({:subject}, {:balance}, 0, 0, {:fetched})
ON CONFLICT (subject) DO UPDATE SET
  balance_cents = EXCLUDED.balance_cents,
  spent_nano    = 0,
  fetched_at_ns = EXCLUDED.fetched_at_ns`
	}
	return retrySQLiteBusy(ctx, b.driverName, func() error {
		_, err := b.db.WithContext(ctx).NewQuery(q).Bind(dbx.Params{
			"subject": subject,
			"balance": cents,
			"fetched": now.UnixNano(),
		}).Execute()
		return err
	})
}

func (b *SQLBalanceLedgerBackend) Snapshot(ctx context.Context, subject string, ttl time.Duration, now time.Time) (balance, reserved int64, fresh, known bool, err error) {
	var row struct {
		BalanceCents  int64 `db:"balance_cents"`
		ReservedCents int64 `db:"reserved_cents"`
		FetchedAtNs   int64 `db:"fetched_at_ns"`
	}
	qerr := retrySQLiteBusy(ctx, b.driverName, func() error {
		return b.db.WithContext(ctx).
			NewQuery("SELECT balance_cents, reserved_cents, fetched_at_ns FROM " + balanceLedgerTable + " WHERE subject = {:subject}").
			Bind(dbx.Params{"subject": subject}).
			One(&row)
	})
	if errors.Is(qerr, sql.ErrNoRows) {
		return 0, 0, false, false, nil
	}
	if qerr != nil {
		return 0, 0, false, false, qerr
	}
	fetched := time.Unix(0, row.FetchedAtNs)
	return row.BalanceCents, row.ReservedCents, now.Sub(fetched) <= ttl, true, nil
}

func (b *SQLBalanceLedgerBackend) Available(ctx context.Context, subject string) (cents int64, known bool, err error) {
	var row struct {
		BalanceCents  int64 `db:"balance_cents"`
		ReservedCents int64 `db:"reserved_cents"`
		SpentNano     int64 `db:"spent_nano"`
	}
	qerr := retrySQLiteBusy(ctx, b.driverName, func() error {
		return b.db.WithContext(ctx).
			NewQuery("SELECT balance_cents, reserved_cents, spent_nano FROM " + balanceLedgerTable + " WHERE subject = {:subject}").
			Bind(dbx.Params{"subject": subject}).
			One(&row)
	})
	if errors.Is(qerr, sql.ErrNoRows) {
		return 0, false, nil
	}
	if qerr != nil {
		return 0, false, qerr
	}
	avail := row.BalanceCents - row.ReservedCents - (row.SpentNano+nanoPerCent-1)/nanoPerCent
	return avail, true, nil
}

func (b *SQLBalanceLedgerBackend) reserveSQL() string {
	if b.isMySQL() {
		return `UPDATE ` + balanceLedgerTable + `
   SET reserved_cents = reserved_cents + {:est}
 WHERE subject = {:subject}
   AND (balance_cents - reserved_cents - ((spent_nano + 9999999) DIV 10000000)) >= {:est}`
	}
	return `UPDATE ` + balanceLedgerTable + `
   SET reserved_cents = reserved_cents + {:est}
 WHERE subject = {:subject}
   AND (balance_cents - reserved_cents - ((spent_nano + 9999999) / 10000000)) >= {:est}`
}

func (b *SQLBalanceLedgerBackend) Reserve(ctx context.Context, subject string, estCents int64) (bool, error) {
	var granted bool
	err := retrySQLiteBusy(ctx, b.driverName, func() error {
		res, qerr := b.db.WithContext(ctx).NewQuery(b.reserveSQL()).Bind(dbx.Params{
			"subject": subject,
			"est":     estCents,
		}).Execute()
		if qerr != nil {
			return qerr
		}
		n, rerr := res.RowsAffected()
		if rerr != nil {
			return rerr
		}
		granted = n == 1
		return nil
	})
	return granted, err
}

func (b *SQLBalanceLedgerBackend) ReserveIdempotent(ctx context.Context, subject, idempotencyKey string, estCents int64) (bool, error) {
	holdKey := subject + "\x00" + idempotencyKey
	var insertHoldSQL string
	if b.isMySQL() {
		insertHoldSQL = `INSERT IGNORE INTO ` + balanceLedgerHoldTable + ` (hold_key, subject, est_cents, created_at_ns)
VALUES ({:key}, {:subject}, {:est}, {:created})`
	} else {
		insertHoldSQL = `INSERT INTO ` + balanceLedgerHoldTable + ` (hold_key, subject, est_cents, created_at_ns)
VALUES ({:key}, {:subject}, {:est}, {:created})
ON CONFLICT (hold_key) DO NOTHING`
	}

	var granted bool
	err := retrySQLiteBusy(ctx, b.driverName, func() error {
		tx, txErr := b.db.Begin()
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()

		insRes, insErr := tx.NewQuery(insertHoldSQL).Bind(dbx.Params{
			"key":     holdKey,
			"subject": subject,
			"est":     estCents,
			"created": time.Now().UnixNano(),
		}).Execute()
		if insErr != nil {
			return insErr
		}
		insRows, rerr := insRes.RowsAffected()
		if rerr != nil {
			return rerr
		}
		if insRows == 0 {
			// Hold key was already recorded — idempotent replay, do not double-reserve.
			granted = true
			return tx.Commit()
		}

		updRes, updErr := tx.NewQuery(b.reserveSQL()).Bind(dbx.Params{
			"subject": subject,
			"est":     estCents,
		}).Execute()
		if updErr != nil {
			return updErr
		}
		updRows, rerr := updRes.RowsAffected()
		if rerr != nil {
			return rerr
		}
		if updRows != 1 {
			// Insufficient funds or unknown subject — rollback deletes the hold row.
			granted = false
			return nil
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		granted = true
		return nil
	})
	return granted, err
}

func (b *SQLBalanceLedgerBackend) SettleNano(ctx context.Context, subject string, estCents, actualNano int64) error {
	var q string
	if b.isMySQL() {
		// MySQL evaluates SET assignments left-to-right, so balance_cents MUST
		// read spent_nano BEFORE spent_nano is overwritten.
		q = `UPDATE ` + balanceLedgerTable + `
   SET reserved_cents = CASE WHEN reserved_cents > {:est} THEN reserved_cents - {:est} ELSE 0 END,
       balance_cents  = balance_cents - ((spent_nano + {:nano}) DIV 10000000),
       spent_nano     = MOD(spent_nano + {:nano}, 10000000)
 WHERE subject = {:subject}`
	} else {
		q = `UPDATE ` + balanceLedgerTable + `
   SET reserved_cents = CASE WHEN reserved_cents > {:est} THEN reserved_cents - {:est} ELSE 0 END,
       balance_cents  = balance_cents - ((spent_nano + {:nano}) / 10000000),
       spent_nano     = (spent_nano + {:nano}) % 10000000
 WHERE subject = {:subject}`
	}
	return retrySQLiteBusy(ctx, b.driverName, func() error {
		_, err := b.db.WithContext(ctx).NewQuery(q).Bind(dbx.Params{
			"subject": subject,
			"est":     estCents,
			"nano":    actualNano,
		}).Execute()
		return err
	})
}

func (b *SQLBalanceLedgerBackend) EvictIdle(ctx context.Context, cutoff time.Time) error {
	cutoffNs := cutoff.UnixNano()
	return retrySQLiteBusy(ctx, b.driverName, func() error {
		if _, err := b.db.WithContext(ctx).
			NewQuery("DELETE FROM " + balanceLedgerTable + " WHERE reserved_cents = 0 AND fetched_at_ns < {:cutoff}").
			Bind(dbx.Params{"cutoff": cutoffNs}).
			Execute(); err != nil {
			return err
		}
		_, err := b.db.WithContext(ctx).
			NewQuery("DELETE FROM " + balanceLedgerHoldTable + " WHERE created_at_ns < {:cutoff}").
			Bind(dbx.Params{"cutoff": cutoffNs}).
			Execute()
		return err
	})
}

// ── Shared KV / Valkey atomic Lua backend ────────────────────────────────────

const (
	kvBalanceKeyPrefix  = "ai:balance:ledger:"
	kvBalanceHoldPrefix = "ai:balance:hold:"
	kvBalanceHoldTTLSec = 600 // 10 minutes
)

var (
	kvSetBalanceScript = kv.NewScript(`
redis.call('HSET', KEYS[1], 'balance_cents', ARGV[1], 'spent_nano', '0', 'fetched_at_ns', ARGV[2])
if redis.call('HEXISTS', KEYS[1], 'reserved_cents') == 0 then
  redis.call('HSET', KEYS[1], 'reserved_cents', '0')
end
return 1
`)

	kvReserveScript = kv.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 0 then
  return 0
end
if KEYS[2] ~= '' and redis.call('EXISTS', KEYS[2]) == 1 then
  return 1
end
local bal = tonumber(redis.call('HGET', KEYS[1], 'balance_cents') or '0')
local res = tonumber(redis.call('HGET', KEYS[1], 'reserved_cents') or '0')
local nano = tonumber(redis.call('HGET', KEYS[1], 'spent_nano') or '0')
local est = tonumber(ARGV[1])
local ceil_nano = math.floor((nano + 9999999) / 10000000)
local avail = bal - res - ceil_nano
if avail < est then
  return 0
end
redis.call('HINCRBY', KEYS[1], 'reserved_cents', est)
if KEYS[2] ~= '' then
  redis.call('SET', KEYS[2], tostring(est), 'EX', tonumber(ARGV[2]))
end
return 1
`)

	kvSettleScript = kv.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 0 then
  return 0
end
local bal = tonumber(redis.call('HGET', KEYS[1], 'balance_cents') or '0')
local res = tonumber(redis.call('HGET', KEYS[1], 'reserved_cents') or '0')
local nano = tonumber(redis.call('HGET', KEYS[1], 'spent_nano') or '0')
local est = tonumber(ARGV[1])
local actual = tonumber(ARGV[2])
res = res - est
if res < 0 then
  res = 0
end
nano = nano + actual
local whole = math.floor(nano / 10000000)
bal = bal - whole
nano = nano - (whole * 10000000)
redis.call('HSET', KEYS[1], 'balance_cents', tostring(bal), 'reserved_cents', tostring(res), 'spent_nano', tostring(nano))
return 1
`)

	kvEvictIfIdleScript = kv.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 0 then
  return 0
end
local res = tonumber(redis.call('HGET', KEYS[1], 'reserved_cents') or '0')
local fetched = tonumber(redis.call('HGET', KEYS[1], 'fetched_at_ns') or '0')
if res == 0 and fetched < tonumber(ARGV[1]) then
  redis.call('DEL', KEYS[1])
  return 1
end
return 0
`)
)

// KVBalanceLedgerBackend executes BalanceLedger operations atomically on a
// shared Hanzo KV / Valkey server using single-threaded server-side Lua scripts.
type KVBalanceLedgerBackend struct {
	client *kv.Client
	prefix string
}

// NewKVBalanceLedgerBackend creates a distributed KV balance ledger backend.
func NewKVBalanceLedgerBackend(client *kv.Client) *KVBalanceLedgerBackend {
	return &KVBalanceLedgerBackend{
		client: client,
		prefix: kvBalanceKeyPrefix,
	}
}

func (b *KVBalanceLedgerBackend) Name() string { return "kv" }

func (b *KVBalanceLedgerBackend) ledgerKey(subject string) string {
	return b.prefix + subject
}

func (b *KVBalanceLedgerBackend) holdKey(subject, key string) string {
	if key == "" {
		return ""
	}
	return kvBalanceHoldPrefix + subject + ":" + key
}

func (b *KVBalanceLedgerBackend) SetBalance(ctx context.Context, subject string, cents int64, now time.Time) error {
	return kvSetBalanceScript.Run(ctx, b.client, []string{b.ledgerKey(subject)},
		strconv.FormatInt(cents, 10),
		strconv.FormatInt(now.UnixNano(), 10),
	).Err()
}

func (b *KVBalanceLedgerBackend) hmgetInt64s(ctx context.Context, subject string) (bal, res, nano, fetchedNs int64, known bool, err error) {
	vals, err := b.client.HMGet(ctx, b.ledgerKey(subject),
		"balance_cents", "reserved_cents", "spent_nano", "fetched_at_ns",
	).Result()
	if err != nil {
		return 0, 0, 0, 0, false, err
	}
	if len(vals) < 4 || vals[0] == nil {
		return 0, 0, 0, 0, false, nil
	}
	parse := func(v any) (int64, error) {
		if v == nil {
			return 0, nil
		}
		s, ok := v.(string)
		if !ok {
			return 0, fmt.Errorf("unexpected kv hash value type %T", v)
		}
		return strconv.ParseInt(s, 10, 64)
	}
	if bal, err = parse(vals[0]); err != nil {
		return 0, 0, 0, 0, false, err
	}
	if res, err = parse(vals[1]); err != nil {
		return 0, 0, 0, 0, false, err
	}
	if nano, err = parse(vals[2]); err != nil {
		return 0, 0, 0, 0, false, err
	}
	if fetchedNs, err = parse(vals[3]); err != nil {
		return 0, 0, 0, 0, false, err
	}
	return bal, res, nano, fetchedNs, true, nil
}

func (b *KVBalanceLedgerBackend) Snapshot(ctx context.Context, subject string, ttl time.Duration, now time.Time) (balance, reserved int64, fresh, known bool, err error) {
	bal, res, _, fetchedNs, kn, err := b.hmgetInt64s(ctx, subject)
	if err != nil || !kn {
		return 0, 0, false, false, err
	}
	return bal, res, now.Sub(time.Unix(0, fetchedNs)) <= ttl, true, nil
}

func (b *KVBalanceLedgerBackend) Available(ctx context.Context, subject string) (cents int64, known bool, err error) {
	bal, res, nano, _, kn, err := b.hmgetInt64s(ctx, subject)
	if err != nil || !kn {
		return 0, false, err
	}
	return bal - res - (nano+nanoPerCent-1)/nanoPerCent, true, nil
}

func (b *KVBalanceLedgerBackend) Reserve(ctx context.Context, subject string, estCents int64) (bool, error) {
	return b.ReserveIdempotent(ctx, subject, "", estCents)
}

func (b *KVBalanceLedgerBackend) ReserveIdempotent(ctx context.Context, subject, idempotencyKey string, estCents int64) (bool, error) {
	keys := []string{b.ledgerKey(subject), b.holdKey(subject, idempotencyKey)}
	n, err := kvReserveScript.Run(ctx, b.client, keys,
		strconv.FormatInt(estCents, 10),
		strconv.Itoa(kvBalanceHoldTTLSec),
	).Int64()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

func (b *KVBalanceLedgerBackend) SettleNano(ctx context.Context, subject string, estCents, actualNano int64) error {
	return kvSettleScript.Run(ctx, b.client, []string{b.ledgerKey(subject)},
		strconv.FormatInt(estCents, 10),
		strconv.FormatInt(actualNano, 10),
	).Err()
}

func (b *KVBalanceLedgerBackend) EvictIdle(ctx context.Context, cutoff time.Time) error {
	cutoffStr := strconv.FormatInt(cutoff.UnixNano(), 10)
	var cursor uint64
	for {
		keys, next, err := b.client.Scan(ctx, cursor, b.prefix+"*", 100).Result()
		if err != nil {
			return err
		}
		for _, k := range keys {
			if err := kvEvictIfIdleScript.Run(ctx, b.client, []string{k}, cutoffStr).Err(); err != nil {
				return err
			}
		}
		cursor = next
		if cursor == 0 {
			return nil
		}
	}
}
