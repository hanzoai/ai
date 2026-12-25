// Copyright 2023-2025 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package outbox keeps rows on their way to the warehouse in the service's own
// database until the warehouse has confirmed them. A row is written before its
// request is over, so neither a slow or absent warehouse nor a process that ends
// loses one.
//
// Rows travel in batches, and a batch never changes once it is made: the same rows
// go out in the same order under the same token however often it takes. That is what
// lets the warehouse recognise a batch it already stored, when it stored it and the
// answer was lost, in the table and in every summary that hangs off it.
//
// Every process of the service delivers. Which batch is whose is decided in the
// database, one claim at a time, and a claim lapses: a process that ends in the
// middle of a delivery leaves its batch to the next.
package outbox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"hanzo.ai/ai/log"
	"hanzo.ai/backoff"
	"hanzo.ai/dbx"
)

const (
	batchRows = 500              // rows sent together at most
	gather    = 5 * time.Second  // how long a new row waits for company
	idle      = 30 * time.Second // the pause when nothing announces a row
	sendLimit = 5 * time.Minute  // one delivery; an insert on a busy warehouse takes minutes
	lease     = 2 * sendLimit    // how long a batch belongs to the process that claimed it
	putLimit  = 2 * time.Second  // what a request waits for its row to be kept
	again     = 3 * time.Second  // the beat at which rows not yet kept are tried
	aside     = time.Hour        // the pause of a row the warehouse cannot take
	late      = 15 * time.Minute // a row older than this is reported
	lastPut   = 5 * time.Second  // what a stopping process spends on rows not yet kept
)

// pause is how long a batch that was not confirmed waits. There is no last try.
var pause = backoff.Policy{Initial: 5 * time.Second, Max: 5 * time.Minute, Factor: 2, Jitter: 0.25}

// UsageOutbox is one row on its way (table usage_outbox).
type UsageOutbox struct {
	Id      string `db:"pk"`
	Data    string // the row, as its sender reads it
	Batch   string // the batch it goes out in; "" until it has one
	Created int64  `type:"bigint"` // Unix milliseconds
	Due     int64  `type:"bigint"` // Unix milliseconds: the batch is nobody's from then on
	Tries   int
}

// Batch is what one delivery carries.
type Batch struct {
	Token string // the same for the same rows, always
	Tries int    // 1 the first time
	Rows  []string
}

// Refused is a sender's word that row Index can never be stored as it is, and that
// nothing of the batch was sent. The row is set aside and the others go on.
type Refused struct {
	Index int
	Err   error
}

func (r *Refused) Error() string { return fmt.Sprintf("row %d: %v", r.Index, r.Err) }
func (r *Refused) Unwrap() error { return r.Err }

// Box is the outbox in one process.
type Box struct {
	db   func() *dbx.DB
	send func(context.Context, Batch) error // nil only when the warehouse confirmed
	seen func(rows int64, oldest time.Duration)
	now  func() time.Time

	kick chan struct{}

	mu      sync.Mutex
	made    *dbx.DB       // the database the table is known to be in
	waiting []UsageOutbox // rows the database did not take yet
}

// New is a box in db, which may be nil while the service has no database. send
// delivers a batch; seen, when given, is told what is waiting and since when.
func New(db func() *dbx.DB, send func(context.Context, Batch) error, seen func(int64, time.Duration)) *Box {
	return &Box{db: db, send: send, seen: seen, now: time.Now, kick: make(chan struct{}, 1)}
}

// Put keeps a row. When it returns, the row is in the database, or, when the
// database did not take it in time, in this process, which goes on trying until it
// does; only then is there an error to report, and only then can the row be lost.
func (b *Box) Put(ctx context.Context, data string) error {
	row := UsageOutbox{Id: uuid.NewString(), Data: data, Created: b.now().UnixMilli()}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), putLimit)
	defer cancel()
	err := b.keep(ctx, row)
	if err != nil {
		b.mu.Lock()
		b.waiting = append(b.waiting, row)
		b.mu.Unlock()
	}
	select {
	case b.kick <- struct{}{}:
	default:
	}
	return err
}

// Run delivers until ctx ends. Then it makes a last attempt to keep the rows the
// database had not taken; what is in the database another process delivers.
func (b *Box) Run(ctx context.Context) {
	held := make(chan struct{})
	go func() { defer close(held); b.hold(ctx) }()
	failed := 0
	for ctx.Err() == nil {
		n, err := b.deliver(ctx)
		b.report(ctx)
		wait := idle
		switch {
		case err != nil && ctx.Err() == nil:
			log.Warn("usage outbox: not delivered, will be tried again: %v", err)
			wait = pause.Delay(failed)
			failed++
		case n > 0:
			failed = 0
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		case <-b.kick:
			// A failing warehouse is not asked more often because calls come in.
			sleep(ctx, max(gather, wait*time.Duration(min(failed, 1))))
		}
	}
	<-held
	last, cancel := context.WithTimeout(context.WithoutCancel(ctx), lastPut)
	defer cancel()
	if n, err := b.retake(last); n > 0 {
		log.Error("usage outbox: %d rows were kept nowhere when the process ended: %v", n, err)
	}
}

// hold brings the rows the database did not take there as soon as it takes them, on a
// beat of its own: until then this process alone has them, and what the warehouse does
// must not make that last longer.
func (b *Box) hold(ctx context.Context) {
	var said time.Time
	for ctx.Err() == nil {
		sleep(ctx, again)
		round, cancel := context.WithTimeout(ctx, lastPut)
		n, err := b.retake(round)
		cancel()
		if n > 0 && time.Since(said) > time.Minute {
			log.Error("usage outbox: %d rows are held in memory only: %v", n, err)
			said = time.Now()
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// keep writes one row to the database. A row written twice is one row.
func (b *Box) keep(ctx context.Context, row UsageOutbox) error {
	db, err := b.ready(ctx)
	if err != nil {
		return err
	}
	_, err = db.NewQuery("INSERT INTO {{usage_outbox}} ([[id]], [[data]], [[batch]], [[created]], [[due]], [[tries]]) " +
		"VALUES ({:id}, {:data}, '', {:created}, 0, 0) ON CONFLICT ([[id]]) DO NOTHING").
		Bind(dbx.Params{"id": row.Id, "data": row.Data, "created": row.Created}).WithContext(ctx).Execute()
	return err
}

// ready is the database with the table in it. The table is made here and not only
// with the service's schema, because a host may skip that when it starts.
func (b *Box) ready(ctx context.Context) (*dbx.DB, error) {
	db := b.db()
	if db == nil {
		return nil, errors.New("usage outbox: no database")
	}
	b.mu.Lock()
	made := b.made == db
	b.mu.Unlock()
	if made {
		return db, nil
	}
	if err := db.WithContext(ctx).Sync(&UsageOutbox{}); err != nil {
		return nil, fmt.Errorf("usage outbox: table: %w", err)
	}
	b.mu.Lock()
	b.made = db
	b.mu.Unlock()
	return db, nil
}

// retake tries the rows the database did not take, and answers how many are left and
// what stopped it.
func (b *Box) retake(ctx context.Context) (int, error) {
	b.mu.Lock()
	rows := b.waiting
	b.waiting = nil
	b.mu.Unlock()
	var (
		left []UsageOutbox
		err  error
	)
	for i, row := range rows {
		if err = b.keep(ctx, row); err != nil {
			left = rows[i:]
			break
		}
	}
	b.mu.Lock()
	b.waiting = append(left, b.waiting...)
	n := len(b.waiting)
	b.mu.Unlock()
	return n, err
}

// deliver claims one batch, sends it and, once the warehouse confirmed it, removes
// it. It answers how many rows are done.
func (b *Box) deliver(ctx context.Context) (int, error) {
	db, err := b.ready(ctx)
	if err != nil {
		return 0, err
	}
	batch, rows, err := b.claim(ctx, db)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	limit, cancel := context.WithTimeout(ctx, sendLimit)
	defer cancel()
	for {
		err = b.send(limit, batch)
		var bad *Refused
		if !errors.As(err, &bad) || bad.Index < 0 || bad.Index >= len(rows) {
			break
		}
		log.Error("usage outbox: row %s is set aside, the warehouse cannot take it: %v", rows[bad.Index].Id, bad.Err)
		if err = b.setAside(ctx, db, rows[bad.Index].Id); err != nil {
			break
		}
		rows = append(rows[:bad.Index:bad.Index], rows[bad.Index+1:]...)
		batch.Rows = append(batch.Rows[:bad.Index:bad.Index], batch.Rows[bad.Index+1:]...)
		if len(rows) == 0 {
			return 0, nil
		}
	}
	// Whatever became of the delivery is written down even when the process is told
	// to stop meanwhile.
	note, done := context.WithTimeout(context.WithoutCancel(ctx), lastPut)
	defer done()
	if err != nil {
		due := b.now().Add(pause.Delay(batch.Tries - 1))
		if ctx.Err() != nil {
			due = b.now()
		}
		_, noted := db.NewQuery("UPDATE {{usage_outbox}} SET [[due]] = {:due} WHERE [[batch]] = {:batch}").
			Bind(dbx.Params{"due": due.UnixMilli(), "batch": batch.Token}).WithContext(note).Execute()
		return 0, errors.Join(fmt.Errorf("%d rows, try %d: %w", len(rows), batch.Tries, err), noted)
	}
	_, err = db.NewQuery("DELETE FROM {{usage_outbox}} WHERE [[batch]] = {:batch}").
		Bind(dbx.Params{"batch": batch.Token}).WithContext(note).Execute()
	return len(rows), err
}

// claim takes the batch that has been due the longest, or makes one of the rows that
// have none. Claims are made one after the other in the whole service, so that two
// processes never hold parts of one batch; the lock lasts for these few statements
// and not for the delivery.
func (b *Box) claim(ctx context.Context, db *dbx.DB) (Batch, []UsageOutbox, error) {
	var (
		batch Batch
		rows  []UsageOutbox
	)
	err := db.TransactionalContext(ctx, nil, func(tx *dbx.Tx) error {
		if !strings.HasPrefix(db.DriverName(), "sqlite") {
			var mine bool
			if err := tx.NewQuery("SELECT pg_try_advisory_xact_lock(hashtext('usage_outbox'), hashtext(current_schema()))").
				WithContext(ctx).Row(&mine); err != nil || !mine {
				return err
			}
		}
		now := b.now()
		var due []string
		if err := tx.NewQuery("SELECT [[batch]] FROM {{usage_outbox}} WHERE [[batch]] <> '' AND [[due]] <= {:now} ORDER BY [[due]] LIMIT 1").
			Bind(dbx.Params{"now": now.UnixMilli()}).WithContext(ctx).Column(&due); err != nil {
			return err
		}
		if len(due) == 1 {
			batch.Token = due[0]
		} else {
			batch.Token = uuid.NewString()
			if _, err := tx.NewQuery("UPDATE {{usage_outbox}} SET [[batch]] = {:batch} WHERE [[id]] IN " +
				"(SELECT [[id]] FROM {{usage_outbox}} WHERE [[batch]] = '' ORDER BY [[created]], [[id]] LIMIT {:limit})").
				Bind(dbx.Params{"batch": batch.Token, "limit": batchRows}).WithContext(ctx).Execute(); err != nil {
				return err
			}
		}
		if _, err := tx.NewQuery("UPDATE {{usage_outbox}} SET [[due]] = {:due}, [[tries]] = [[tries]] + 1 WHERE [[batch]] = {:batch}").
			Bind(dbx.Params{"due": now.Add(lease).UnixMilli(), "batch": batch.Token}).WithContext(ctx).Execute(); err != nil {
			return err
		}
		return tx.NewQuery("SELECT * FROM {{usage_outbox}} WHERE [[batch]] = {:batch} ORDER BY [[created]], [[id]]").
			Bind(dbx.Params{"batch": batch.Token}).WithContext(ctx).All(&rows)
	})
	if err != nil {
		return Batch{}, nil, fmt.Errorf("usage outbox: claim: %w", err)
	}
	for _, row := range rows {
		batch.Tries = row.Tries
		batch.Rows = append(batch.Rows, row.Data)
	}
	return batch, rows, nil
}

// setAside gives a row a batch of its own, to be tried again much later: whatever
// refuses it may be mended by then, and nobody else waits for it.
func (b *Box) setAside(ctx context.Context, db *dbx.DB, id string) error {
	_, err := db.NewQuery("UPDATE {{usage_outbox}} SET [[batch]] = {:batch}, [[due]] = {:due} WHERE [[id]] = {:id}").
		Bind(dbx.Params{"batch": uuid.NewString(), "due": b.now().Add(aside).UnixMilli(), "id": id}).WithContext(ctx).Execute()
	return err
}

// Waiting is how many rows are not confirmed yet and how old the oldest is.
func (b *Box) Waiting(ctx context.Context) (int64, time.Duration, error) {
	db, err := b.ready(ctx)
	if err != nil {
		return 0, 0, err
	}
	var rows, first int64
	if err := db.NewQuery("SELECT COUNT(*), COALESCE(MIN([[created]]), 0) FROM {{usage_outbox}}").
		WithContext(ctx).Row(&rows, &first); err != nil {
		return 0, 0, err
	}
	b.mu.Lock()
	rows += int64(len(b.waiting))
	if len(b.waiting) > 0 && (first == 0 || b.waiting[0].Created < first) {
		first = b.waiting[0].Created
	}
	b.mu.Unlock()
	if rows == 0 {
		return 0, 0, nil
	}
	return rows, b.now().Sub(time.UnixMilli(first)), nil
}

func (b *Box) report(ctx context.Context) {
	rows, oldest, err := b.Waiting(ctx)
	if err != nil {
		return
	}
	if b.seen != nil {
		b.seen(rows, oldest)
	}
	if oldest > late {
		log.Error("usage outbox: %d rows wait for the warehouse, the oldest for %s", rows, oldest.Round(time.Second))
	}
}
