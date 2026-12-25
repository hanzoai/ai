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

package outbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"hanzo.ai/dbx"
	_ "hanzo.ai/sqlite"
)

// warehouse stores as the real one does: a block it has seen under a token within
// the window it takes once, in the table and in the summary; without that the summary
// counts it again, while the table keeps one row per id.
type warehouse struct {
	mu      sync.Mutex
	window  time.Duration
	tokens  map[string]time.Time
	table   map[string]int
	summary int
	inserts int
	answer  func(try int) (store bool, err error)
	now     func() time.Time
}

func (w *warehouse) send(ctx context.Context, b Batch) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, r := range b.Rows {
		if strings.HasPrefix(r, "bad") {
			return &Refused{Index: i, Err: errors.New("not a number")}
		}
	}
	w.inserts++
	store, err := true, error(nil)
	if w.answer != nil {
		store, err = w.answer(w.inserts)
	}
	if at, seen := w.tokens[b.Token]; store && !(seen && w.now().Sub(at) < w.window) {
		w.tokens[b.Token] = w.now()
		for _, r := range b.Rows {
			w.table[r]++
			w.summary++
		}
	}
	return err
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) pass(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// each runs a test on both engines the service runs on.
func each(t *testing.T, run func(t *testing.T, db *dbx.DB)) {
	t.Run("sqlite", func(t *testing.T) {
		db, err := dbx.Open("sqlite", filepath.Join(t.TempDir(), "box.db")+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		run(t, db)
	})
	t.Run("postgres", func(t *testing.T) {
		db, err := dbx.Open("pgx", postgres(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		run(t, db)
	})
}

// postgres starts a server of this test's own, reached through a socket only.
func postgres(t *testing.T) string {
	initdb, err := exec.LookPath("initdb")
	if err != nil {
		t.Skip("no postgres on this machine")
	}
	if os.Geteuid() == 0 {
		t.Skip("postgres refuses to run as root")
	}
	dir, err := os.MkdirTemp("/tmp", "box") // a socket's path has to be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	data := filepath.Join(dir, "d")
	if out, err := exec.Command(initdb, "-D", data, "-U", "t", "-A", "trust", "--no-sync").CombinedOutput(); err != nil {
		t.Fatalf("initdb: %v\n%s", err, out)
	}
	ctl := filepath.Join(filepath.Dir(initdb), "pg_ctl")
	if out, err := exec.Command(ctl, "-D", data, "-w", "-l", filepath.Join(dir, "log"),
		"-o", "-c listen_addresses='' -c fsync=off -k "+dir, "start").CombinedOutput(); err != nil {
		t.Fatalf("pg_ctl: %v\n%s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command(ctl, "-D", data, "-m", "immediate", "-w", "stop").Run() })
	return "host=" + dir + " user=t dbname=postgres"
}

// setup gives a clock, a warehouse and a way to open boxes on db. The table is there
// before the first row, as it is in a service that has started: Put's own time limit
// is for one insert, not for a server that is only just up.
func setup(t *testing.T, db *dbx.DB) (*clock, *warehouse, func() *Box) {
	t.Helper()
	c := &clock{t: time.UnixMilli(1798170000000)}
	w := &warehouse{window: time.Hour, tokens: map[string]time.Time{}, table: map[string]int{}, now: c.now}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := New(func() *dbx.DB { return db }, w.send, nil).ready(ctx); err != nil {
		t.Fatal(err)
	}
	return c, w, func() *Box {
		b := New(func() *dbx.DB { return db }, w.send, nil)
		b.now = c.now
		return b
	}
}

func put(t *testing.T, b *Box, from, to int) {
	t.Helper()
	for i := from; i < to; i++ {
		if err := b.Put(context.Background(), fmt.Sprintf("row-%04d", i)); err != nil {
			t.Fatal(err)
		}
	}
}

// exactly fails unless every row is stored once, in the table and in the summary,
// and none waits any more.
func exactly(t *testing.T, b *Box, w *warehouse, rows int) {
	t.Helper()
	if len(w.table) != rows || w.summary != rows {
		t.Fatalf("%d rows stored, the summary counts %d, want %d", len(w.table), w.summary, rows)
	}
	for id, n := range w.table {
		if n != 1 {
			t.Fatalf("%s is stored %d times", id, n)
		}
	}
	if n, _, err := b.Waiting(context.Background()); err != nil || n != 0 {
		t.Fatalf("%d rows still wait (%v)", n, err)
	}
}

// drain delivers until nothing waits, letting the clock run between the tries.
func drain(t *testing.T, b *Box, c *clock, step time.Duration) {
	t.Helper()
	for range 60 {
		_, _ = b.deliver(context.Background())
		if n, _, err := b.Waiting(context.Background()); err == nil && n == 0 {
			return
		}
		c.pass(step)
	}
	t.Fatal("rows still wait after 60 tries")
}

func TestARefusingWarehouseLosesNothing(t *testing.T) {
	each(t, func(t *testing.T, db *dbx.DB) {
		c, w, open := setup(t, db)
		w.answer = func(try int) (bool, error) {
			if try <= 12 { // far more than the three tries a row used to have
				return false, errors.New("connection refused")
			}
			return true, nil
		}
		b := open()
		put(t, b, 0, 700) // more than one batch
		drain(t, b, c, 6*time.Minute)
		exactly(t, b, w, 700)
	})
}

func TestARowStoredWithoutAnAnswerCountsOnce(t *testing.T) {
	each(t, func(t *testing.T, db *dbx.DB) {
		c, w, open := setup(t, db)
		w.answer = func(try int) (bool, error) {
			if try%2 == 1 {
				return true, context.DeadlineExceeded // stored, but nobody heard
			}
			return true, nil
		}
		b := open()
		put(t, b, 0, 40)
		if _, err := b.deliver(context.Background()); err == nil {
			t.Fatal("a delivery without an answer passed as confirmed")
		}
		put(t, b, 40, 80) // calls go on meanwhile and must not join the batch that is out
		drain(t, b, c, 6*time.Minute)
		exactly(t, b, w, 80)
	})
}

// The process is gone after the warehouse stored the batch and before that was
// written down. Another process finds the batch once the claim lapses.
func TestAProcessKilledMidDeliveryLosesNothing(t *testing.T) {
	each(t, func(t *testing.T, db *dbx.DB) {
		c, w, open := setup(t, db)
		killed := open()
		put(t, killed, 0, 30)
		batch, rows, err := killed.claim(context.Background(), db)
		if err != nil || len(rows) != 30 {
			t.Fatalf("claimed %d rows, %v", len(rows), err)
		}
		if err := w.send(context.Background(), batch); err != nil {
			t.Fatal(err)
		}

		next := open()
		if n, err := next.deliver(context.Background()); n != 0 || err != nil {
			t.Fatalf("a batch another process holds was taken: %d rows, %v", n, err)
		}
		c.pass(lease + time.Second)
		drain(t, next, c, time.Minute)
		exactly(t, next, w, 30)
		if w.inserts != 2 {
			t.Fatalf("%d inserts, want the first and its repetition", w.inserts)
		}
	})
}

func TestProcessesShareTheWorkWithoutOverlap(t *testing.T) {
	each(t, func(t *testing.T, db *dbx.DB) {
		_, w, open := setup(t, db)
		put(t, open(), 0, 2200)
		var wg sync.WaitGroup
		for range 3 {
			b := open()
			wg.Go(func() {
				for range 200 {
					if n, _, err := b.Waiting(context.Background()); err == nil && n == 0 {
						return
					}
					_, _ = b.deliver(context.Background())
				}
			})
		}
		wg.Wait()
		exactly(t, open(), w, 2200)
		if w.inserts != 5 {
			t.Fatalf("%d inserts for 2200 rows, want 5 of up to %d", w.inserts, batchRows)
		}
	})
}

func TestARowNobodyCanStoreHoldsNoOtherUp(t *testing.T) {
	each(t, func(t *testing.T, db *dbx.DB) {
		c, w, open := setup(t, db)
		b := open()
		put(t, b, 0, 5)
		if err := b.Put(context.Background(), "bad"); err != nil {
			t.Fatal(err)
		}
		put(t, b, 5, 9)
		if n, err := b.deliver(context.Background()); n != 9 || err != nil {
			t.Fatalf("%d rows went, %v; want the 9 good ones", n, err)
		}
		if len(w.table) != 9 || w.summary != 9 {
			t.Fatalf("%d rows stored", len(w.table))
		}
		n, _, _ := b.Waiting(context.Background())
		if n != 1 {
			t.Fatalf("%d rows wait, want the bad one: it is reported, never dropped", n)
		}
		c.pass(aside + time.Second)
		_, _ = b.deliver(context.Background())
		if n, _, _ := b.Waiting(context.Background()); n != 1 {
			t.Fatalf("%d rows wait after another try, want 1", n)
		}
	})
}

func TestADatabaseThatIsAwayIsWaitedFor(t *testing.T) {
	each(t, func(t *testing.T, db *dbx.DB) {
		c, w, open := setup(t, db)
		b := open()
		var mu sync.Mutex
		away := true
		b.db = func() *dbx.DB {
			mu.Lock()
			defer mu.Unlock()
			if away {
				return nil
			}
			return db
		}
		for i := range 3 {
			if err := b.Put(context.Background(), fmt.Sprintf("row-%04d", i)); err == nil {
				t.Fatal("a row held in memory only was reported as kept")
			}
		}
		if left, err := b.retake(context.Background()); left != 3 || err == nil {
			t.Fatalf("%d rows held, %v; want 3", left, err)
		}
		mu.Lock()
		away = false
		mu.Unlock()
		if left, err := b.retake(context.Background()); left != 0 || err != nil {
			t.Fatalf("%d rows still held, %v", left, err)
		}
		drain(t, b, c, time.Minute)
		exactly(t, b, w, 3)
	})
}

func TestRunDeliversAndStops(t *testing.T) {
	each(t, func(t *testing.T, db *dbx.DB) {
		_, w, open := setup(t, db)
		b := open()
		b.now = time.Now
		ctx, stop := context.WithCancel(context.Background())
		over := make(chan struct{})
		put(t, b, 0, 20)
		go func() { b.Run(ctx); close(over) }()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if n, _, err := b.Waiting(context.Background()); err == nil && n == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("nothing was delivered")
			}
		}
		stop()
		select {
		case <-over:
		case <-time.After(lastPut + time.Second):
			t.Fatal("it does not stop")
		}
		exactly(t, b, w, 20)
	})
}

// TestAHeldRowDoesNotWaitForTheWarehouse: warehouse and database are away, the
// database comes back. The row is in it within seconds, although the delivery has
// failed so often by then that it pauses for minutes.
func TestAHeldRowDoesNotWaitForTheWarehouse(t *testing.T) {
	each(t, func(t *testing.T, db *dbx.DB) {
		_, _, open := setup(t, db)
		b := open()
		b.now = time.Now
		put(t, b, 0, 3)
		var mu sync.Mutex
		var away bool
		b.db = func() *dbx.DB {
			mu.Lock()
			defer mu.Unlock()
			if away {
				return nil
			}
			return db
		}
		failed := make(chan struct{}, 100)
		b.send = func(context.Context, Batch) error {
			failed <- struct{}{}
			return errors.New("the warehouse is away")
		}
		ctx, stop := context.WithCancel(context.Background())
		over := make(chan struct{})
		go func() { b.Run(ctx); close(over) }()
		defer func() { stop(); <-over }()
		<-failed // from here on the delivery pauses

		mu.Lock()
		away = true
		mu.Unlock()
		if err := b.Put(context.Background(), "held"); err == nil {
			t.Fatal("a row held in memory only was reported as kept")
		}
		mu.Lock()
		away = false
		mu.Unlock()
		for back := time.Now(); ; time.Sleep(50 * time.Millisecond) {
			var n int
			if err := db.NewQuery("SELECT COUNT(*) FROM {{usage_outbox}} WHERE [[data]] = 'held'").Row(&n); err != nil {
				t.Fatal(err)
			}
			if n == 1 {
				break
			}
			if time.Since(back) > 10*time.Second {
				t.Fatal("the row is still in memory only")
			}
		}
	})
}

// TestAnotherDatabaseGetsTheTable: a host may take its database back and hand over
// another one later.
func TestAnotherDatabaseGetsTheTable(t *testing.T) {
	open := func() *dbx.DB {
		db, err := dbx.Open("sqlite", filepath.Join(t.TempDir(), "box.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := open()
	b := New(func() *dbx.DB { return db }, nil, nil)
	put(t, b, 0, 1)
	db = open()
	put(t, b, 1, 2)
}
