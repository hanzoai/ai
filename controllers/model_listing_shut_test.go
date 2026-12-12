package controllers

import (
	"bufio"
	"strings"
	"testing"
)

func TestServableDropsOnlyWhatTheClosedLaneRefuses(t *testing.T) {
	in := []modelInfo{
		{ID: "vendor/paid-thing"},
		{ID: "vendor/free-thing", Free: true},
		{ID: "zen6", Family: "zen"},
	}
	got := servable(append([]modelInfo(nil), in...))
	if len(got) != 2 || got[0].ID != "vendor/free-thing" || got[1].ID != "zen6" {
		t.Fatalf("servable = %+v", got)
	}
}

func TestAnEmptyStreamIsAnErrorNotACleanEnd(t *testing.T) {
	var out strings.Builder
	w := bufio.NewWriter(&out)
	relayZenStream(w, strings.NewReader(": PROCESSING\n\n: PROCESSING\n\n"), nil, nil)
	if !strings.Contains(out.String(), `"code":"empty_stream"`) {
		t.Fatalf("no error frame: %q", out.String())
	}
	out.Reset()
	relayZenStream(w, strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n"), nil, nil)
	if strings.Contains(out.String(), "empty_stream") {
		t.Fatalf("a stream with content got an error frame: %q", out.String())
	}
}
