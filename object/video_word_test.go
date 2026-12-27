package object

import "testing"

func TestPopulateWordCountMap(t *testing.T) {
	v := &Video{}
	if err := v.PopulateWordCountMap("en"); err != nil {
		t.Fatalf("empty segments returned error: %v", err)
	}
	if v.WordCountMap != nil {
		t.Fatalf("expected nil map for empty segments, got %v", v.WordCountMap)
	}

	v.Segments = []*Label{
		{Text: "hello world! hello 12345 go"},
		{Text: "人工智能技术"},
	}
	if err := v.PopulateWordCountMap("en"); err != nil {
		t.Fatalf("PopulateWordCountMap failed: %v", err)
	}
	if got := v.WordCountMap["hello"]; got != 2 {
		t.Fatalf("expected hello=2, got %d (map=%v)", got, v.WordCountMap)
	}
	if got := v.WordCountMap["world"]; got != 1 {
		t.Fatalf("expected world=1, got %d (map=%v)", got, v.WordCountMap)
	}
	if _, ok := v.WordCountMap["12345"]; ok {
		t.Fatalf("expected numeric token excluded, got %v", v.WordCountMap)
	}
	if _, ok := v.WordCountMap["go"]; ok {
		t.Fatalf("expected short token excluded, got %v", v.WordCountMap)
	}
	if got := v.WordCountMap["人工"]; got != 1 {
		t.Fatalf("expected CJK bigram 人工=1, got %d (map=%v)", got, v.WordCountMap)
	}
	if got := v.WordCountMap["技术"]; got != 1 {
		t.Fatalf("expected CJK bigram 技术=1, got %d (map=%v)", got, v.WordCountMap)
	}
}
