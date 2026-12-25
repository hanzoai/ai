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

package object

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	datastore "github.com/hanzo-ds/go"
	metric "lux.network/metric"

	"hanzo.ai/ai/outbox"
	"hanzo.ai/dbx"
)

// A usage row reaches hanzo.cloud_usage through the outbox: it is kept in ai's own
// database before its request is over, and sent from there until the warehouse has
// confirmed it. The table replaces by id and its reads count an id once; the
// summaries that hang off it (hanzo.usage_rollup_daily, analytics.rollup_ai_*) add up
// what each insert brings, so a repeated insert has to be recognised as one. That is
// the token's work, and it holds for as long as the table remembers its blocks
// (replicated_deduplication_window_seconds, an hour); storedAlready covers the rest.
var usageBox = sync.OnceValue(func() *outbox.Box {
	return outbox.New(func() *dbx.DB {
		if adapter == nil {
			return nil
		}
		return adapter.db
	}, sendUsage, func(rows int64, oldest time.Duration) {
		usageWaiting.Set(float64(rows))
		usageOldest.Set(oldest.Seconds())
	})
})

var (
	usageWaiting = metric.NewGauge(metric.GaugeOpts{
		Name: "cloud_usage_outbox_rows",
		Help: "Usage rows the warehouse has not confirmed yet",
	})
	usageOldest = metric.NewGauge(metric.GaugeOpts{
		Name: "cloud_usage_outbox_oldest_seconds",
		Help: "Age of the oldest usage row the warehouse has not confirmed yet",
	})
)

// usageRun is the delivery in this process, while there is one.
var usageRun struct {
	sync.Mutex
	stop context.CancelFunc
	over chan struct{}
}

func startUsageOutbox() {
	usageRun.Lock()
	defer usageRun.Unlock()
	if usageRun.stop != nil {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	over := make(chan struct{})
	usageRun.stop, usageRun.over = stop, over
	go func() {
		defer close(over)
		usageBox().Run(ctx)
	}()
}

// StopUsageOutbox ends the delivery before the host takes its database back. What is
// in the database another process delivers.
func StopUsageOutbox() {
	usageRun.Lock()
	defer usageRun.Unlock()
	if usageRun.stop == nil {
		return
	}
	usageRun.stop()
	<-usageRun.over
	usageRun.stop, usageRun.over = nil, nil
}

// KeepUsage keeps one usage row, its values in CloudUsageColumns order, until the
// warehouse has it. An error says that the row is held in this process alone for now.
func KeepUsage(ctx context.Context, values []any) error {
	data, err := usageRow(values)
	if err != nil {
		return err
	}
	return usageBox().Put(ctx, data)
}

// usageRow is a row as the outbox keeps it: the table's columns and nothing else.
func usageRow(values []any) (string, error) {
	if len(values) != len(CloudUsageColumns) {
		return "", fmt.Errorf("usage row: %d values for %d columns", len(values), len(CloudUsageColumns))
	}
	row := make(map[string]any, len(values))
	for i, name := range CloudUsageColumns {
		row[name] = values[i]
	}
	data, err := json.Marshal(row)
	return string(data), err
}

// sendUsage stores a batch and returns nil once the warehouse has confirmed it.
func sendUsage(ctx context.Context, b outbox.Batch) error {
	datastoreMu.RLock()
	conn := datastoreConn
	datastoreMu.RUnlock()
	if conn == nil {
		return errors.New("datastore: not connected")
	}
	if err := EnsureCloudUsageTable(ctx); err != nil {
		return fmt.Errorf("ensure cloud_usage: %w", err)
	}
	return storeUsage(ctx, conn, "hanzo.cloud_usage", b)
}

// storeUsage inserts a batch into table, one block under the batch's token.
func storeUsage(ctx context.Context, conn datastore.Conn, table string, b outbox.Batch) error {
	rows, columns, err := readUsage(b.Rows)
	if err != nil {
		return err
	}
	if b.Tries > 1 {
		if stored, err := storedAlready(ctx, conn, table, rows); err != nil || stored {
			return err
		}
	}
	ctx = datastore.Context(ctx, datastore.WithSettings(datastore.Settings{
		// The answer has to mean "stored", and the block has to be this batch alone.
		"async_insert":               0,
		"insert_deduplicate":         1,
		"insert_deduplication_token": b.Token,
		"deduplicate_blocks_in_dependent_materialized_views": 1,
	}))
	batch, err := conn.PrepareBatch(ctx, "INSERT INTO "+table+" ("+strings.Join(columns, ", ")+")")
	if err != nil {
		return err
	}
	defer batch.Close()
	types := batch.Columns()
	for i, row := range rows {
		values := make([]any, len(columns))
		for j, name := range columns {
			value := reflect.New(types[j].ScanType())
			if raw, ok := row[name]; ok {
				if err := json.Unmarshal(raw, value.Interface()); err != nil {
					return &outbox.Refused{Index: i, Err: fmt.Errorf("%s: %w", name, err)}
				}
			}
			values[j] = value.Elem().Interface()
		}
		if err := batch.Append(values...); err != nil {
			return &outbox.Refused{Index: i, Err: err}
		}
	}
	return batch.Send()
}

// readUsage reads the rows of a batch and names the columns they have between them,
// in an order that is the same every time.
func readUsage(data []string) ([]map[string]json.RawMessage, []string, error) {
	rows := make([]map[string]json.RawMessage, len(data))
	names := map[string]bool{}
	for i, d := range data {
		if err := json.Unmarshal([]byte(d), &rows[i]); err != nil {
			return nil, nil, &outbox.Refused{Index: i, Err: err}
		}
		for name := range rows[i] {
			if strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
				return nil, nil, &outbox.Refused{Index: i, Err: fmt.Errorf("%q is no column", name)}
			}
			names[name] = true
		}
	}
	return rows, slices.Sorted(maps.Keys(names)), nil
}

// everyCopy is where to look for the rows of table: in all its copies, because one may
// not have yet what another has stored, or in the table itself when it has no others.
// A copy that does not answer fails the question: it may be the one with the rows.
func everyCopy(ctx context.Context, conn datastore.Conn, table string) (string, error) {
	database, name, _ := strings.Cut(table, ".")
	var engine string
	if err := conn.QueryRow(ctx, "SELECT engine FROM system.tables WHERE database = ? AND name = ?", database, name).Scan(&engine); err != nil {
		return "", fmt.Errorf("engine of %s: %w", table, err)
	}
	if !strings.HasPrefix(engine, "Replicated") {
		return table, nil
	}
	return "clusterAllReplicas('{cluster}', " + table + ")", nil
}

// storedAlready reports whether the table holds every row of the batch: it was stored
// by a try whose answer was lost, longer ago than the table remembers its blocks. A
// block is stored whole or not at all, so one missing row means none was.
func storedAlready(ctx context.Context, conn datastore.Conn, table string, rows []map[string]json.RawMessage) (bool, error) {
	type key struct {
		id string
		at int64
	}
	want := map[key]bool{}
	ids := make([]string, 0, len(rows))
	var first, last time.Time
	for i, row := range rows {
		var id string
		var at time.Time
		if err := cmp.Or(json.Unmarshal(row["id"], &id), json.Unmarshal(row["timestamp"], &at)); err != nil {
			return false, &outbox.Refused{Index: i, Err: err}
		}
		want[key{id, at.Unix()}] = true
		ids = append(ids, id)
		if i == 0 || at.Before(first) {
			first = at
		}
		if at.After(last) {
			last = at
		}
	}
	copies, err := everyCopy(ctx, conn, table)
	if err != nil {
		return false, err
	}
	found, err := conn.Query(ctx, "SELECT DISTINCT id, toInt64(toUnixTimestamp(timestamp)) FROM "+copies+
		" WHERE timestamp >= fromUnixTimestamp(?) AND timestamp <= fromUnixTimestamp(?) AND id IN (?)"+
		" SETTINGS skip_unavailable_shards = 0",
		first.Unix(), last.Unix(), ids)
	if err != nil {
		return false, err
	}
	defer found.Close()
	for found.Next() {
		var k key
		if err := found.Scan(&k.id, &k.at); err != nil {
			return false, err
		}
		delete(want, k)
	}
	return len(want) == 0, found.Err()
}
