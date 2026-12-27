package object

import (
	"testing"

	"hanzo.ai/dbx"
)

// TestARowFiledBeforeOrganizationsReads: adding the organization to a table that has
// rows leaves them reading as naming none, and so does a row an older binary inserts
// afterwards.
func TestARowFiledBeforeOrganizationsReads(t *testing.T) {
	old := func() []any {
		type Task struct {
			Owner string `db:"pk" json:"owner"`
			Name  string `db:"pk" json:"name"`
		}
		type Scale Task
		type Video Task
		return []any{&Task{}, &Scale{}, &Video{}}
	}()
	restore, err := UseMemoryDB("file:"+t.Name()+"?mode=memory&cache=shared", old...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	file := func(name string) {
		for _, table := range []string{"task", "scale", "video"} {
			if _, err := adapter.db.Insert(table, dbx.Params{"owner": "admin", "name": name}).Execute(); err != nil {
				t.Fatal(err)
			}
		}
	}
	file("before")
	for _, model := range []any{&Task{}, &Scale{}, &Video{}} {
		if err := syncModel(adapter.db, model); err != nil {
			t.Fatal(err)
		}
	}
	file("after")
	for _, table := range []string{"task", "scale", "video"} {
		var unread int
		if err := adapter.db.NewQuery("SELECT COUNT(*) FROM " + table + " WHERE organization IS NULL").Row(&unread); err != nil || unread != 0 {
			t.Errorf("%s holds %d rows whose organization is NULL (%v)", table, unread, err)
		}
		if rows, err := queryCount(filedQuery("acme", "admin", -1, -1, "", "", "", ""), table); err != nil || rows != 0 {
			t.Errorf("acme lists %d %ss that name no organization (%v)", rows, table, err)
		}
	}
}
