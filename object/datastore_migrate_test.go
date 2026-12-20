package object

import (
	"strings"
	"testing"
)

func names(cols []column) string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = c.name
	}
	return strings.Join(out, ",")
}

func TestAdditive(t *testing.T) {
	for _, tc := range []struct {
		name, stmt, table, cols string
	}{
		{"one column", "ALTER TABLE hanzo.cloud_usage ADD COLUMN IF NOT EXISTS byo UInt8", "hanzo.cloud_usage", "byo"},
		{"default with quotes", "ALTER TABLE hanzo.research_run ADD COLUMN IF NOT EXISTS agent_model LowCardinality(String) DEFAULT ''", "hanzo.research_run", "agent_model"},
		{"comma inside the type", "ALTER TABLE hanzo.eval_traces ADD COLUMN IF NOT EXISTS start_time DateTime64(3, 'UTC')", "hanzo.eval_traces", "start_time"},
		{"many clauses over lines", "\nALTER TABLE hanzo.compute_samples\n  ADD COLUMN IF NOT EXISTS cpu_util        Float32,\n  ADD COLUMN IF NOT EXISTS model           LowCardinality(String),\n  ADD COLUMN IF NOT EXISTS kv_cache        Float32", "hanzo.compute_samples", "cpu_util,model,kv_cache"},
		{"quoted names", "alter table `hanzo`.`t` add column if not exists `a` String", "`hanzo`.`t`", "a"},
	} {
		table, cols, ok := additive(tc.stmt)
		if !ok || table != tc.table || names(cols) != tc.cols {
			t.Errorf("%s: additive = %q %q %v, want %q %q", tc.name, table, names(cols), ok, tc.table, tc.cols)
		}
	}
}

// A statement that does anything but add columns is executed as written: rewriting
// it could drop the other command along with a column that is already there.
func TestAdditiveLeavesOtherStatements(t *testing.T) {
	for _, stmt := range []string{
		"CREATE TABLE IF NOT EXISTS hanzo.t (a UInt8) ENGINE = MergeTree ORDER BY a",
		"CREATE DATABASE IF NOT EXISTS hanzo",
		"ALTER TABLE hanzo.t ADD COLUMN a UInt8",
		"ALTER TABLE hanzo.t ADD COLUMN IF NOT EXISTS a UInt8, MODIFY COLUMN b String",
		"ALTER TABLE hanzo.t DROP COLUMN IF EXISTS a",
		"ALTER TABLE hanzo.t ADD INDEX IF NOT EXISTS i a TYPE minmax",
		"ALTER TABLE hanzo.t ON CLUSTER c ADD COLUMN IF NOT EXISTS a UInt8",
		"ALTER TABLE hanzo.t MODIFY SETTING parts_to_throw_insert = 3000",
		"ALTER TABLE hanzo.t ADD COLUMN IF NOT EXISTS a",
		"INSERT INTO hanzo.t (a) VALUES (?)",
	} {
		if table, cols, ok := additive(stmt); ok {
			t.Errorf("additive(%q) = %q %q, want it left alone", stmt, table, names(cols))
		}
	}
}

func TestMissing(t *testing.T) {
	_, cols, ok := additive("ALTER TABLE hanzo.t ADD COLUMN IF NOT EXISTS a UInt8, ADD COLUMN IF NOT EXISTS at DateTime64(3, 'UTC'), ADD COLUMN IF NOT EXISTS c String DEFAULT ''")
	if !ok {
		t.Fatal("additive refused an additive statement")
	}
	for _, tc := range []struct {
		name string
		have []string
		want string
	}{
		{"every column present sends nothing", []string{"a", "at", "c", "other"}, ""},
		{"only the absent ones are sent, in one statement", []string{"a"}, "ALTER TABLE hanzo.t ADD COLUMN IF NOT EXISTS at DateTime64(3, 'UTC'), ADD COLUMN IF NOT EXISTS c String DEFAULT ''"},
		{"a table with no columns gets the whole statement", nil, "ALTER TABLE hanzo.t ADD COLUMN IF NOT EXISTS a UInt8, ADD COLUMN IF NOT EXISTS at DateTime64(3, 'UTC'), ADD COLUMN IF NOT EXISTS c String DEFAULT ''"},
	} {
		have := map[string]bool{}
		for _, h := range tc.have {
			have[h] = true
		}
		if got := missing("hanzo.t", cols, have); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}
