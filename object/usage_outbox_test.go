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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	datastore "github.com/hanzo-ds/go"

	"hanzo.ai/ai/outbox"
)

// usageValues is a row of the size and the types the writer hands over.
func usageValues(id string, at time.Time) []any {
	return []any{
		id, at, "acme", "acme/ada", "acme", "",
		"zen", "zen", "hanzo", "api", "", "h", "s", "t",
		id,
		int(1200), int(80), int(1280),
		int(0), int(0),
		int64(3), "usd", "success", "a \"quoted\"\nline, 'and' \\ more",
		uint8(1), uint8(0), "192.0.2.1",
		uint8(0), int64(0), "main",
		int64(21_000_000), int64(30_000_000), int64(-9_000_000), uint8(0), uint8(0),
		int64(0),
		"", int(0), "zen", "hanzo", "", int64(0),
		"unknown", "unknown",
	}
}

func usageBatch(t *testing.T, token string, tries, rows int, at time.Time) outbox.Batch {
	t.Helper()
	b := outbox.Batch{Token: token, Tries: tries}
	for i := range rows {
		row, err := usageRow(usageValues(fmt.Sprintf("%s-%d", token, i), at.Add(time.Duration(i)*time.Second)))
		if err != nil {
			t.Fatal(err)
		}
		b.Rows = append(b.Rows, row)
	}
	return b
}

func TestAUsageRowHoldsTheTablesColumnsOnly(t *testing.T) {
	row, err := usageRow(usageValues("a", time.Unix(1798170000, 0).UTC()))
	if err != nil {
		t.Fatal(err)
	}
	var kept map[string]json.RawMessage
	if err := json.Unmarshal([]byte(row), &kept); err != nil {
		t.Fatal(err)
	}
	if len(kept) != len(CloudUsageColumns) {
		t.Fatalf("%d columns kept, the table has %d", len(kept), len(CloudUsageColumns))
	}
	for _, name := range CloudUsageColumns {
		if _, ok := kept[name]; !ok {
			t.Errorf("%s is missing", name)
		}
	}
	if _, err := usageRow([]any{"a"}); err == nil {
		t.Error("a row short of values was kept")
	}
}

func TestAStrangeColumnIsRefused(t *testing.T) {
	_, _, err := readUsage([]string{`{"id":"a"}`, `{"id) SELECT 1 --":"b"}`})
	var bad *outbox.Refused
	if !errors.As(err, &bad) || bad.Index != 1 {
		t.Fatalf("got %v, want row 1 refused", err)
	}
}

// TestUsageIsStoredOnce runs against real servers: DATASTORE_COPIES names the copies
// of one replicated table, host:port each, separated by commas.
func TestUsageIsStoredOnce(t *testing.T) {
	copies := strings.Split(os.Getenv("DATASTORE_COPIES"), ",")
	if copies[0] == "" {
		t.Skip("DATASTORE_COPIES is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db := fmt.Sprintf("usage_once_%d", time.Now().UnixNano())
	var conns []datastore.Conn
	run := func(c datastore.Conn, stmt string) {
		t.Helper()
		if err := c.Exec(ctx, stmt); err != nil {
			t.Fatalf("%v\n%s", err, stmt)
		}
	}
	ddl := strings.Replace(cloudUsageTableDDL, "hanzo.cloud_usage", db+".cloud_usage", 1)
	for i, addr := range copies {
		c, err := datastore.Open(datastoreOptions(addr, "default", "default", ""))
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
		run(c, "CREATE DATABASE "+db)
		t.Cleanup(func() { _ = c.Exec(context.Background(), "DROP DATABASE "+db+" SYNC"); _ = c.Close() })
		run(c, strings.Replace(ddl, "ReplacingMergeTree()", fmt.Sprintf("ReplicatedReplacingMergeTree('/%s/usage', 'c%d')", db, i), 1))
		run(c, fmt.Sprintf("CREATE TABLE %s.daily (day Date, model String, requests UInt64, cost_nano Int64) "+
			"ENGINE = ReplicatedSummingMergeTree('/%s/daily', 'c%d') ORDER BY (model, day)", db, db, i))
		run(c, fmt.Sprintf("CREATE MATERIALIZED VIEW %s.daily_mv TO %s.daily AS SELECT toDate(timestamp) AS day, model, "+
			"toUInt64(count()) AS requests, toInt64(sum(cost_nano)) AS cost_nano FROM %s.cloud_usage GROUP BY day, model", db, db, db))
	}
	table := db + ".cloud_usage"
	at := time.Unix(1798170000, 0).UTC()
	count := func(when string, want uint64) {
		t.Helper()
		for i, c := range conns {
			run(c, "SYSTEM SYNC REPLICA "+table)
			run(c, "SYSTEM SYNC REPLICA "+db+".daily")
			var rows, ids, requests uint64
			var cost int64
			if err := c.QueryRow(ctx, "SELECT count(), uniqExact(id) FROM "+table).Scan(&rows, &ids); err != nil {
				t.Fatal(err)
			}
			if err := c.QueryRow(ctx, "SELECT sum(requests), sum(cost_nano) FROM "+db+".daily").Scan(&requests, &cost); err != nil {
				t.Fatal(err)
			}
			if rows != want || ids != want || requests != want || cost != int64(want)*21_000_000 {
				t.Fatalf("%s, copy %d: %d rows, %d ids, the summary has %d requests and %d; want %d", when, i, rows, ids, requests, cost, want)
			}
		}
	}

	first := usageBatch(t, "first", 1, 40, at)
	if err := storeUsage(ctx, conns[0], table, first); err != nil {
		t.Fatal(err)
	}
	count("stored", 40)

	// The answer was lost: the same batch goes to another copy, which recognises it.
	again := conns[1%len(conns)]
	if err := storeUsage(ctx, again, table, first); err != nil {
		t.Fatal(err)
	}
	count("sent twice", 40)

	// The same rows long after: the table has forgotten the block, and is asked.
	late := first
	late.Token, late.Tries = "forgotten", 2
	if err := storeUsage(ctx, again, table, late); err != nil {
		t.Fatal(err)
	}
	count("sent again after the window", 40)

	second := usageBatch(t, "second", 2, 25, at)
	if err := storeUsage(ctx, again, table, second); err != nil {
		t.Fatal(err)
	}
	count("another batch, on its second try", 65)

	broken := usageBatch(t, "broken", 1, 3, at)
	broken.Rows[2] = strings.Replace(broken.Rows[2], `"prompt_tokens":1200`, `"prompt_tokens":-1`, 1)
	err := storeUsage(ctx, again, table, broken)
	var bad *outbox.Refused
	if !errors.As(err, &bad) || bad.Index != 2 {
		t.Fatalf("got %v, want row 2 refused", err)
	}
	count("a batch with a row that cannot be stored", 65)

	var got, text string
	var margin int64
	if err := again.QueryRow(ctx, "SELECT toString(timestamp, 'UTC'), error_msg, margin_nano FROM "+table+" WHERE id = 'first-1'").Scan(&got, &text, &margin); err != nil {
		t.Fatal(err)
	}
	if want := at.Add(time.Second).Format(time.DateTime); got != want || margin != -9_000_000 || !strings.HasPrefix(text, "a \"quoted\"\nline") {
		t.Fatalf("read back %q %q %d", got, text, margin)
	}
}
