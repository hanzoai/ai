package routers

import (
	"net/http"
	"strings"
	"testing"

	iam "hanzo.ai/ai/internal/iam"
	"zap-proto.io/zip"
)

// TestReadsAcrossTenantsAreSuperAdminOnly holds the machine readout and every
// listing with no owner in its query to the SuperAdmin, with preview mode on: a
// stranger is asked to sign in and an org admin is refused.
func TestReadsAcrossTenantsAreSuperAdminOnly(t *testing.T) {
	t.Setenv("DISABLE_PREVIEW_MODE", "false")
	admin := &iam.User{Owner: "maxpower", Name: "dave", IsAdmin: true}
	for _, path := range []string{
		"/v1/ai/system",
		"/v1/ai/files/global",
		"/v1/ai/videos/global",
		"/v1/ai/scales/global",
		"/v1/ai/tasks/global",
		"/v1/ai/activities",
	} {
		if got := asUser(t, "GET", path, nil).through(permissionFilter).status(); got != http.StatusUnauthorized {
			t.Errorf("a stranger's GET %s = %d, want 401", path, got)
		}
		if got := asUser(t, "GET", path, admin).through(permissionFilter).status(); got != http.StatusForbidden {
			t.Errorf("an org admin's GET %s = %d, want 403", path, got)
		}
		if got := asSuper(t, "GET", path, &iam.User{Owner: "admin", Name: "z"}).through(permissionFilter).status(); got == http.StatusUnauthorized || got == http.StatusForbidden {
			t.Errorf("the SuperAdmin's GET %s = %d, want through", path, got)
		}
	}
}

// TestNoPrometheusReadout: metrics leave through the host's push to o11y, so this
// service serves no exposition of its own.
func TestNoPrometheusReadout(t *testing.T) {
	app := zip.New(zip.Config{DisableStartupMessage: true, ReadBufferSize: 32 << 10})
	Register(app)
	table := Patterns(app)
	for _, path := range []string{"/v1/metrics", "/v1/ai/prometheus"} {
		if _, ok := table[path]; ok {
			t.Errorf("%s is registered", path)
		}
	}
}

// TestTheTableAsksForAVerifiedCaller sweeps every route of the resource table with no
// credential and with one that proves nothing. Both are strangers: only the entries
// openEntries names answer them, with preview mode on.
func TestTheTableAsksForAVerifiedCaller(t *testing.T) {
	t.Setenv("DISABLE_PREVIEW_MODE", "false")
	member := &iam.User{Owner: "maxpower", Name: "carol"}
	app := zip.New(zip.Config{DisableStartupMessage: true, ReadBufferSize: 32 << 10})
	Register(app)
	swept := 0
	for pattern := range Patterns(app) {
		path := strings.NewReplacer(":owner", "acme", ":name", "thing").Replace(pattern)
		for _, method := range []string{"GET", "POST", "PATCH", "PUT", "DELETE"} {
			key := policyKey(path, method)
			if key == "" {
				continue
			}
			swept++
			for who, q := range map[string]probe{
				"no credential":  ask(method, path),
				"a junk bearer":  withKey(method, path, "not-a-real-token"),
				"a forged token": withKey(method, path, "eyJhbGciOiJub25lIn0.eyJvd25lciI6ImFkbWluIn0.c2lnbmF0dXJl"),
			} {
				got := q.through(permissionFilter).status()
				if isOpen(key) {
					if got == http.StatusUnauthorized && strings.HasPrefix(key, "get-") {
						t.Errorf("%s %s (%s) refuses %s, and it is open", method, path, key, who)
					}
					continue
				}
				if got != http.StatusUnauthorized {
					t.Errorf("%s %s (%s) with %s = %d, want 401", method, path, key, who, got)
				}
			}
		}
	}
	if swept < 100 {
		t.Fatalf("swept %d entries; the table is larger than that, so the sweep is not reading it", swept)
	}
	if got := asUser(t, "GET", "/v1/ai/tasks", member).through(permissionFilter).status(); got != http.StatusOK {
		t.Errorf("a member's own tasks = %d, want through", got)
	}
}
