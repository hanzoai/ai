package controllers

import (
	"net/http"
	"testing"

	iam "hanzo.ai/ai/internal/iam"
)

// TestPreviewMakesNobodyAnAdmin: preview mode opens reads, and grants a caller
// nothing — on HTTP and on the ZAP door alike.
func TestPreviewMakesNobodyAnAdmin(t *testing.T) {
	forcePreviewOn(t)
	if visit(http.MethodDelete, "/v1/ai/router/data").RequireAdmin() {
		t.Error("RequireAdmin passed a caller with no credential")
	}
	if _, refuse := zapRequireAdmin(t.Context(), ""); refuse == nil {
		t.Error("zapRequireAdmin passed a caller with no credential")
	}
}

// TestScalesAskWhoIsReading: the listing names its reader before it reads a row, so
// ?owner= cannot name somebody else's.
func TestScalesAskWhoIsReading(t *testing.T) {
	forcePreviewOn(t)
	c := visit(http.MethodGet, "/v1/ai/scales?owner=somebody")
	c.GetScales()
	if got := answered(c); got != http.StatusUnauthorized {
		t.Errorf("a stranger's scales = %d, want 401", got)
	}
}

// TestARowIsOpenedByWhoHoldsIt: the row names its owner, and only that person, an
// admin of that organization, or the SuperAdmin holds it — whatever preview says.
func TestARowIsOpenedByWhoHoldsIt(t *testing.T) {
	forcePreviewOn(t)
	alice := &iam.User{Owner: "acme", Name: "alice"}
	boss := &iam.User{Owner: "acme", Name: "boss", IsAdmin: true}
	for _, tc := range []struct {
		who   string
		user  *iam.User
		owner string
		want  bool
	}{
		{"nobody", nil, "alice", false},
		{"nobody, of a row with no owner", nil, "", false},
		{"its owner", alice, "alice", true},
		{"a colleague", alice, "boss", false},
		{"a member, of the organization's row", alice, "acme", false},
		{"an admin, of the organization's row", boss, "acme", true},
		{"an admin, of another organization's row", boss, "globex", false},
	} {
		if got := holds(tc.user, tc.owner); got != tc.want {
			t.Errorf("%s: holds = %v, want %v", tc.who, got, tc.want)
		}
	}
}
