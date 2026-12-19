package controllers

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

const budgetBody = `{"error":{"message":"This request requires more credits, or fewer max_tokens. You requested up to 32768 tokens, but can only afford 3000. See https://example.com/billing","code":402}}`

func TestLargeRequestLeavesSmallerCallsEligible(t *testing.T) {
	forgetKeys()
	t.Cleanup(forgetKeys)
	n := 0
	do := func(r *http.Request) (*http.Response, error) {
		n++
		if n == 1 {
			return &http.Response{StatusCode: 402, Body: io.NopCloser(strings.NewReader(budgetBody))}, nil
		}
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	}
	r := keyedRequest(t, "https://example.com")
	resp, err := sendKeyed(r, orProvider, nil, "", threeKeys, false, do)
	if err != nil || resp.StatusCode != 200 || n != 2 || cooling(threeKeys[0], false) {
		t.Fatalf("key rotation: err=%v, calls=%d, cooling=%v", err, n, cooling(threeKeys[0], false))
	}
	resp.Body.Close()
	n = 0
	resp, err = sendKeyed(r, orProvider, nil, "", threeKeys[:1], false, do)
	if err != nil || resp.StatusCode != 402 || n != 1 {
		t.Fatalf("last refusal: %v, %d", err, n)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil || string(got) != budgetBody {
		t.Fatal("lost original refusal")
	}
	for _, e := range []error{declined(402, got), &apiError{status: 402, msg: refusalMessage(402, got)}} {
		if faultOf(e) != faultProvider || cooldownFor(e) != 0 || down(e, e.Error()) || !requestBudgetRefusal(e) || strings.Contains(e.Error(), "3000") {
			t.Fatalf("misclassified %v", e)
		}
	}
	if e := relay("model", "vendor", 402, got); upstreamHTTPStatus(e) != 503 || codeOf(e) != codeExhausted {
		t.Fatalf("do not bill caller for a supply failure: %v", e)
	}
}

func TestRequestBudgetConservative(t *testing.T) {
	for _, body := range []string{
		strings.Replace(budgetBody, "afford 3000", "afford 0", 1),
		strings.Replace(budgetBody, "This request", "Prompt: This request", 1),
		`{"error":{"message":"Insufficient credits","metadata":` + budgetBody + `}}`,
		"bad JSON",
		strings.Repeat(" ", 65537) + budgetBody,
	} {
		resp := &http.Response{StatusCode: 402, Body: io.NopCloser(strings.NewReader(body))}
		if requestBudgetResponse(resp) {
			t.Fatal("unexpected budget exception")
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(b) != body {
			t.Fatal("error body was changed")
		}
	}
	if requestBudgetRefusal(billingError("%s", requestBudgetMessage)) || requestBudgetRefusal(nil) ||
		requestBudgetRefusal(declined(400, []byte(budgetBody))) || cooldownFor(declined(402, []byte(`{"error":{"message":"Insufficient credits"}}`))) != coolBroke {
		t.Fatal("changed caller debt, request errors or exhausted-account handling")
	}
}
