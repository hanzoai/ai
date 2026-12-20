package object

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// DatastoreMigrate runs one schema statement on the ledger connection so that
// repeating it costs nothing.
//
// CREATE ... IF NOT EXISTS already has that property. ALTER TABLE ... ADD COLUMN
// IF NOT EXISTS does not on a replicated table: the store commits a new metadata
// version and every replica applies it, whether or not the column was there. An
// ensure pass that replays its additive migrations therefore issues a replicated
// schema change per statement per pass, and the statement waits for every replica
// to apply it.
//
// DatastoreMigrate reads the table's columns first and sends only the clauses whose
// column is absent — one ALTER for all of them — and nothing when none is. A
// statement of any other shape is executed as written.
func DatastoreMigrate(ctx context.Context, stmt string) error {
	return DatastoreMigrateWith(ctx, DatastoreExec, DatastoreQuery, stmt)
}

// DatastoreMigrateWith is DatastoreMigrate over any connection to the store: exec
// runs a statement and query returns rows keyed by column name, as DatastoreExec
// and DatastoreQuery do.
func DatastoreMigrateWith(
	ctx context.Context,
	exec func(context.Context, string, ...any) error,
	query func(context.Context, string, ...any) ([]map[string]any, error),
	stmt string,
) error {
	table, cols, ok := additive(stmt)
	if !ok {
		return exec(ctx, stmt)
	}
	have, err := columnsOf(ctx, query, table)
	if err != nil {
		return fmt.Errorf("read columns of %s: %w", table, err)
	}
	alter := missing(table, cols, have)
	if alter == "" {
		return nil
	}
	return exec(ctx, alter)
}

// column is one ADD COLUMN IF NOT EXISTS clause: the column's name and its whole
// definition (name, type, default) as written.
type column struct {
	name string
	def  string
}

var (
	alterStatement = regexp.MustCompile(`(?is)^\s*ALTER\s+TABLE\s+(\S+)\s+(.+)$`)
	addClause      = regexp.MustCompile(`(?i)\bADD\s+COLUMN\s+IF\s+NOT\s+EXISTS\s+`)
	// otherChange is any ALTER command that is not an additive column. A statement
	// carrying one is never rewritten.
	otherChange = regexp.MustCompile(`(?i)\b(MODIFY|DROP|RENAME|CLEAR|MATERIALIZE|UPDATE|DELETE|ATTACH|DETACH|FREEZE|INDEX|PROJECTION|CONSTRAINT|CLUSTER|SETTING|SETTINGS)\b`)
)

// additive reports the table and columns of a statement made only of
// ADD COLUMN IF NOT EXISTS clauses. ok is false for every other statement.
func additive(stmt string) (table string, cols []column, ok bool) {
	m := alterStatement.FindStringSubmatch(stmt)
	if m == nil {
		return "", nil, false
	}
	table, body := m[1], m[2]
	if otherChange.MatchString(body) {
		return "", nil, false
	}
	parts := addClause.Split(body, -1)
	// Everything before the first clause must be empty, or the statement opens
	// with a command this function does not know.
	if len(parts) < 2 || strings.TrimSpace(parts[0]) != "" {
		return "", nil, false
	}
	for _, p := range parts[1:] {
		def := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(p), ",;"))
		fields := strings.Fields(def)
		if len(fields) < 2 {
			return "", nil, false
		}
		cols = append(cols, column{name: unquote(fields[0]), def: def})
	}
	return table, cols, true
}

// missing is the one ALTER that adds the columns have lacks, or "" when it lacks none.
func missing(table string, cols []column, have map[string]bool) string {
	var add []string
	for _, c := range cols {
		if !have[c.name] {
			add = append(add, "ADD COLUMN IF NOT EXISTS "+c.def)
		}
	}
	if len(add) == 0 {
		return ""
	}
	return "ALTER TABLE " + table + " " + strings.Join(add, ", ")
}

// columnsOf is the set of column names the store holds for table, which is
// "database.table" or a bare table in the connection's database. A table that does
// not exist has none, so its statement is sent whole and fails as it always did.
func columnsOf(ctx context.Context, read func(context.Context, string, ...any) ([]map[string]any, error), table string) (map[string]bool, error) {
	query, args := "SELECT name FROM system.columns WHERE database = currentDatabase() AND table = ?", []any{unquote(table)}
	if db, name, qualified := strings.Cut(table, "."); qualified {
		query, args = "SELECT name FROM system.columns WHERE database = ? AND table = ?", []any{unquote(db), unquote(name)}
	}
	rows, err := read(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	have := make(map[string]bool, len(rows))
	for _, r := range rows {
		if name, ok := r["name"].(string); ok {
			have[name] = true
		}
	}
	return have, nil
}

func unquote(ident string) string { return strings.Trim(ident, "`\"") }
