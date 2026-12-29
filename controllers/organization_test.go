package controllers

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/ai/internal/authtest"
	iam "hanzo.ai/ai/internal/iam"
	"hanzo.ai/ai/object"
)

// tenants stands up two organizations' rows: acme's, and globex's.
func tenants(t *testing.T) {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())
	restore, err := object.UseMemoryDB(dsn, &object.Task{}, &object.Message{}, &object.Chat{},
		&object.Record{}, &object.Provider{}, &object.Store{}, &object.Connection{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	for _, org := range []string{"acme", "globex"} {
		for what, err := range map[string]error{
			"task":    second(object.AddTask(&object.Task{Owner: org + "-user", Organization: org, Name: "task"})),
			"store":   second(object.AddStore(&object.Store{Owner: org, Name: "store", Prompt: org + " prompt"})),
			"message": second(object.AddMessage(&object.Message{Owner: chatOwner, Name: org + "-message", User: org + "-user", Chat: org + "-chat", Organization: org, Text: org + " text"})),
			"record":  third(object.AddRecord(&object.Record{Organization: org, Method: "POST", RequestUri: "/" + org}, "en")),
		} {
			if err != nil {
				t.Fatalf("seed %s's %s: %v", org, what, err)
			}
		}
	}
}

func second[T any](_ T, err error) error { return err }

// signed is a request from user, with an optional body.
func signed(t *testing.T, user iam.User, method, target, body string) *ApiController {
	t.Helper()
	c := visit(method, target)
	c.Fiber().Request().Header.Set("Authorization", authtest.Bearer(t, user))
	c.Fiber().Request().SetBodyString(body)
	return c
}

var boss = iam.User{Owner: "acme", Name: "boss", IsAdmin: true}

// TestAnAdminReadsOneOrganization: an organization's admin runs that organization and
// no other, on every listing and every read by id.
func TestAnAdminReadsOneOrganization(t *testing.T) {
	forcePreviewOn(t)
	tenants(t)
	for name, read := range map[string]struct {
		target string
		do     func(*ApiController)
	}{
		"tasks":             {"/v1/ai/tasks", (*ApiController).GetTasks},
		"tasks, a page":     {"/v1/ai/tasks?pageSize=10&p=1", (*ApiController).GetTasks},
		"every task":        {"/v1/ai/tasks/global", (*ApiController).GetGlobalTasks},
		"senders":           {"/v1/ai/usages/user-names", (*ApiController).GetUsers},
		"usage by user":     {"/v1/ai/usages/by-user", (*ApiController).GetUserTableInfos},
		"a store":           {"/v1/ai/stores/globex/store?id=globex/store", (*ApiController).GetStore},
		"a record by row":   {"/v1/ai/records?id=acme/2", (*ApiController).GetRecord},
		"a session's state": {"/v1/ai/signin-sessions/duplicated?sessionPkId=globex/x", (*ApiController).IsSessionDuplicated},
	} {
		c := signed(t, boss, http.MethodGet, read.target, "")
		read.do(c)
		if said := sent(c); strings.Contains(said, "globex") {
			t.Errorf("%s: acme's admin was told %s", name, said)
		}
	}
	// Both list paths must scope the requested owner and still return the
	// caller's own records, including when another owner is requested.
	for _, query := range []string{"?owner=globex", "?owner=globex&pageSize=10&p=1"} {
		c := signed(t, boss, http.MethodGet, "/v1/ai/records"+query, "")
		c.GetRecords()
		if said := sent(c); strings.Contains(said, "globex") || !strings.Contains(said, "/acme") {
			t.Errorf("records%s: want only acme's rows, got %s", query, said)
		}
	}
	// The same listings still answer the admin's own.
	c := signed(t, boss, http.MethodGet, "/v1/ai/usages/user-names", "")
	c.GetUsers()
	if !strings.Contains(sent(c), "acme-user") {
		t.Errorf("acme's admin sees none of acme's senders: %s", sent(c))
	}
}

// TestARecordIsChangedByItsTenant: a numeric id finds a row by number whatever owner it
// spells, so updates and deletes must check the stored owner.
func TestARecordIsChangedByItsTenant(t *testing.T) {
	forcePreviewOn(t)
	tenants(t)
	theirs := func() *object.Record {
		rows, err := object.GetRecords("globex")
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			return nil
		}
		return rows[0]
	}
	before := theirs()
	if before == nil {
		t.Fatal("globex's record was not seeded")
	}
	id := fmt.Sprintf("acme/%d", before.Id)
	body := fmt.Sprintf(`{"owner":"acme","id":%d,"name":"x","method":"POST","requestUri":"/forged"}`, before.Id)
	signed(t, boss, http.MethodPatch, "/v1/ai/records?id="+id, body).UpdateRecord()
	signed(t, boss, http.MethodDelete, "/v1/ai/records?id="+id, body).DeleteRecord()
	after := theirs()
	if after == nil {
		t.Fatal("acme's admin deleted globex's record")
	}
	if *after != *before {
		t.Errorf("acme's admin changed globex's record:\n before %+v\n after  %+v", *before, *after)
	}

	// An authorized update may change the URI, but cannot move the row.
	mine, err := object.GetRecords("acme")
	if err != nil || len(mine) != 1 {
		t.Fatalf("expected one acme record, got %d (%v)", len(mine), err)
	}
	ownID := mine[0].UniqueId()
	signed(t, boss, http.MethodPatch, "/v1/ai/records?id="+ownID, `{"owner":"globex","organization":"globex","method":"POST","requestUri":"/updated"}`).UpdateRecord()
	updated, err := object.GetRecord(ownID, "en")
	if err != nil || updated == nil || updated.Owner != "acme" || updated.Organization != "acme" || updated.RequestUri != "/updated" {
		t.Errorf("acme's update did not stay in acme: %+v (%v)", updated, err)
	}

	// The body names an organization; the row is filed under the caller's.
	forged := `{"organization":"globex","method":"POST","requestUri":"/forged"}`
	signed(t, boss, http.MethodPost, "/v1/ai/records", forged).AddRecord()
	signed(t, boss, http.MethodPost, "/v1/ai/records/batch?sync=true", "["+forged+"]").AddRecords()
	if rows, err := object.GetRecords("globex"); err != nil || len(rows) != 1 {
		t.Errorf("globex holds %d records (%v), want its own one", len(rows), err)
	}
	if rows, err := object.GetRecords("acme"); err != nil || len(rows) != 3 {
		t.Errorf("acme holds %d records (%v), want its own and the two it filed", len(rows), err)
	}

	globex := iam.User{Owner: "globex", Name: "chief", IsAdmin: true}
	signed(t, globex, http.MethodDelete, "/v1/ai/records", body).DeleteRecord()
	if theirs() != nil {
		t.Error("globex's own admin could not delete globex's record")
	}
}

// TestAnEditStaysInItsOrganization: editing a turn drops every turn after it, so
// neither an admin nor a namesake in another organization may edit it.
func TestAnEditStaysInItsOrganization(t *testing.T) {
	forcePreviewOn(t)
	tenants(t)
	body := `{"name":"globex-message","user":"globex-user","chat":"globex-chat","text":"gone"}`
	for who, user := range map[string]iam.User{
		"another organization's admin": boss,
		"a namesake":                   {Owner: "acme", Name: "globex-user"},
	} {
		signed(t, user, http.MethodPost, "/v1/ai/messages", body).AddMessage()
		got, err := object.GetMessage(chatOwner + "/globex-message")
		if err != nil {
			t.Fatal(err)
		}
		if got == nil || got.Text != "globex text" {
			t.Fatalf("%s rewrote globex's turn: %+v", who, got)
		}
	}
}

func third[T, U any](_ T, _ U, err error) error { return err }
