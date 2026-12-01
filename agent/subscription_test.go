package agent

import (
	"regexp"
	"strings"
	"testing"
)

// A rejected usage window must surface as a UsageLimitError whose text both
// failover layers act on: "status 402" (llmpool: fail over + open the breaker)
// and an explicit quota marker (task chain: rotate to the next vendor).
func TestParseCLIStream_UsageLimitRejected(t *testing.T) {
	out := []byte(`{"type":"system","subtype":"init"}
{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1794646800,"rateLimitType":"five_hour","unifiedWindows":{"five_hour":{"utilization":1.0,"resetsAt":1794646800,"status":"rejected"}}}}
{"type":"result","subtype":"error","is_error":true,"result":"5-hour limit reached ∙ resets 3pm"}
`)
	_, _, err := parseCLIStream(out)
	if err == nil || !isUsageLimitErr(err) {
		t.Fatalf("want UsageLimitError, got %v", err)
	}
	msg := err.Error()
	if !IsQuotaExhaustedMessage(msg) {
		t.Errorf("task chain would NOT rotate: IsQuotaExhaustedMessage(%q)=false", msg)
	}
	if m := regexp.MustCompile(`status (\d{3})`).FindStringSubmatch(msg); m == nil || m[1] != "402" {
		t.Errorf("llmpool would not see status 402 in %q", msg)
	}
	if strings.Contains(strings.ToLower(msg), "rate limit") {
		t.Errorf("message contains 'rate limit' (treated as transient, blocks rotation): %q", msg)
	}
}

// Rejected window but the CLI did not flag an error result and returned no
// text: still a quota refusal.
func TestParseCLIStream_RejectedNoText(t *testing.T) {
	out := []byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":0}}
{"type":"result","subtype":"success","is_error":false,"result":""}
`)
	if _, _, err := parseCLIStream(out); !isUsageLimitErr(err) {
		t.Fatalf("want UsageLimitError, got %v", err)
	}
}

// An is_error result whose text says the plan's limit was hit is a quota error
// even without a rate_limit_event frame.
func TestParseCLIStream_LimitTextOnly(t *testing.T) {
	out := []byte(`{"type":"result","is_error":true,"result":"You've hit your limit · resets 3am (Australia/Sydney)"}`)
	if _, _, err := parseCLIStream(out); !isUsageLimitErr(err) {
		t.Fatalf("want UsageLimitError, got %v", err)
	}
}

// Normal turn with an "allowed" usage window is untouched.
func TestParseCLIStream_AllowedIsNormal(t *testing.T) {
	out := []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"pong"}]}}
{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1794646800,"unifiedWindows":{"five_hour":{"utilization":0.21}}}}
{"type":"result","is_error":false,"result":"pong","usage":{"input_tokens":2,"output_tokens":4}}
`)
	text, usage, err := parseCLIStream(out)
	if err != nil || text != "pong" || usage.OutputTokens != 4 {
		t.Fatalf("got text=%q usage=%+v err=%v", text, usage, err)
	}
}

// Ordinary errors must not be mistaken for quota exhaustion (that would rotate
// vendors on a bug and burn the other subscription).
func TestLooksLikeUsageLimit_Negatives(t *testing.T) {
	for _, s := range []string{
		"prompt is too long: 250000 tokens > 200000 maximum",
		"invalid model: claude-foo",
		"connection reset by peer",
		"context window exceeded",
	} {
		if looksLikeUsageLimit(s) {
			t.Errorf("false positive: %q", s)
		}
	}
	// and a generic CLI error stays a plain error
	_, _, err := parseCLIStream([]byte(`{"type":"result","is_error":true,"result":"invalid model: claude-foo"}`))
	if err == nil || isUsageLimitErr(err) {
		t.Fatalf("generic error misclassified: %v", err)
	}
}
