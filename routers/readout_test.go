package routers

import (
	"net/http"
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
