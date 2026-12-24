package controllers

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/ai/object"
)

// A vendor that does not answer discovery delays no caller past listingWait: the
// held catalogue answers.
func TestAListingDoesNotWaitOnASlowVendor(t *testing.T) {
	withCatalog(t, "probe-wait")
	if _, err := modelListing(nil, nil); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	prev := modelFamilies
	slow := &modelFamily{name: "slow", typ: "Slow", providerFn: func() *object.Provider {
		return &object.Provider{Name: "slow", ProviderUrl: srv.URL}
	}}
	modelFamilies = append(append([]*modelFamily{}, prev...), slow)
	t.Cleanup(func() {
		close(release)
		for { // the check in progress reads modelFamilies
			listing.mu.Lock()
			f := listing.flight
			listing.mu.Unlock()
			if f == nil {
				break
			}
			<-f
		}
		modelFamilies = prev
		srv.Close()
	})

	begun := time.Now()
	for range 3 {
		body, err := modelListing(nil, nil)
		if err != nil || len(body) == 0 {
			t.Fatal(len(body), err)
		}
	}
	if d := time.Since(begun); d > 3*listingWait+time.Second {
		t.Fatalf("three listings took %v behind a vendor that never answered", d)
	}
}
