package model

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/hanzoai/go-openai"
	"github.com/pkoukk/tiktoken-go"
)

// The embedded files are the published dictionaries, byte for byte.
func TestDictionariesAreThePublishedOnes(t *testing.T) {
	for name, want := range map[string]string{
		"cl100k_base": "223921b76ee99bde995b7ff738513eef100fb51d18c93597a113bcffe865b2a7",
		"o200k_base":  "446a9538cb6c348e3516120d7c08b09f57c36495e2acfffe59a5bf8b0cfb1a2d",
	} {
		f, err := dictionaries.Open("bpe/" + name + ".tiktoken.gz")
		if err != nil {
			t.Fatal(err)
		}
		zr, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.New()
		if _, err := io.Copy(sum, zr); err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(sum.Sum(nil)); got != want {
			t.Errorf("%s = %s, want %s", name, got, want)
		}
	}
}

type offline struct{}

func (offline) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, errors.New("asked for " + r.URL.String())
}

// Every encoding a model can lead to loads with no network and an empty cache.
func TestEveryModelCountsOffline(t *testing.T) {
	t.Setenv("TIKTOKEN_CACHE_DIR", t.TempDir())
	prev := http.DefaultTransport
	http.DefaultTransport = offline{}
	t.Cleanup(func() { http.DefaultTransport = prev })

	models := []string{"", "claude-sonnet-4-6", "gpt-5", "o3", "text-davinci-003"}
	for model := range compatibleOpenAIModels {
		models = append(models, model)
	}
	for _, model := range models {
		tkm, err := tiktoken.EncodingForModel(getCompatibleModel(model))
		if err != nil {
			t.Fatalf("%q: %v", model, err)
		}
		if len(tkm.Encode("hello world", nil, nil)) != 2 {
			t.Errorf("%q: hello world is not two tokens", model)
		}
	}
}

// With no dictionary at all, delivered text is still counted, and counting
// answers no error.
func TestTextIsCountedWithoutADictionary(t *testing.T) {
	prev := defaultTiktokenCache
	defaultTiktokenCache = &tiktokenCache{loadEncoding: func(string) (*tiktoken.Tiktoken, error) {
		return nil, errors.New("no dictionary")
	}}
	t.Cleanup(func() { defaultTiktokenCache = prev })

	if n, err := GetTokenSize("gpt-4", "twelve bytes"); err != nil || n != 3 {
		t.Errorf("GetTokenSize = (%d, %v), want (3, nil)", n, err)
	}
	if n, err := GetTokenSize("gpt-4", "a"); err != nil || n != 1 {
		t.Errorf("GetTokenSize of one byte = (%d, %v), want (1, nil)", n, err)
	}
	n, err := OpenaiNumTokensFromMessages([]openai.ChatCompletionMessage{{Role: "user", Content: "twelve bytes"}}, "gpt-4")
	if err != nil || n != 3+1+3+3 {
		t.Errorf("OpenaiNumTokensFromMessages = (%d, %v), want (10, nil)", n, err)
	}
}
