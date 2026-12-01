// Shared plumbing for the subscription-backed CLI providers (claude-cli and
// codex-cli): recognising "this subscription's usage window is used up" and
// reporting it in the exact shape ARTEX's failover machinery acts on.
//
// Two layers decide what happens when a provider errors:
//   - llmpool (per call): statusOf() reads "status NNN" from the error text.
//     402 => fail over to the next profile AND open this profile's breaker
//     immediately (isHardFailure), so it is skipped instead of retried per call.
//   - task chain (per task): IsQuotaExhaustedMessage() advances the task to the
//     next profile only on an explicit quota/credit marker such as
//     "quota exhausted", and deliberately NOT on "rate limit" wording (which it
//     treats as transient). So the message below must avoid "rate limit".
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// cliInvoke runs one stateless model turn through a subscription CLI and
// returns the model's full reply text plus token usage.
type cliInvoke func(ctx context.Context, req llm.CompletionRequest) (string, llm.Usage, error)

// invokeAndParse runs one model turn and extracts the tool call. If the reply
// clearly tries to call a tool (it has a ```tool / ```json fence) but the call
// cannot be parsed even after repair, it asks the model once, in the same
// conversation, to re-send a valid call. Without this, a malformed call became
// a plain-text turn, which ENDS an ARTEX worker's run: the intent died silently
// and the model never learned why.
func invokeAndParse(ctx context.Context, vendor string, invoke cliInvoke, req llm.CompletionRequest) (visible string, calls []llm.ContentBlock, usage llm.Usage, err error) {
	text, usage, err := invoke(ctx, req)
	if err != nil {
		return "", nil, usage, err
	}
	visible, calls = parseCLIReplyCalls(text, req.Tools)
	debugParse(vendor, text, req.Tools, calls)
	if len(calls) > 0 || !looksLikeToolAttempt(text) {
		return visible, calls, usage, nil
	}
	log.Printf("[%s] malformed tool call (%s); asking the model to re-send it", vendor, toolCallProblem(text))
	retry := req
	retry.Messages = append(append([]llm.Message{}, req.Messages...),
		llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock(text)}},
		llm.UserText(malformedCallNudge(text)))
	// The bad reply and the nudge never enter ARTEX's own history (it keeps only
	// the repaired call), so tell a session-based backend not to expect them back
	// on the next turn; otherwise that turn looks like rewritten history and
	// starts a whole new session.
	text2, usage2, err2 := invoke(withSessionOnlyTail(ctx, 2), retry)
	usage.Add(usage2)
	if err2 != nil {
		return visible, nil, usage, nil // keep the original turn rather than fail it
	}
	v2, c2 := parseCLIReplyCalls(text2, req.Tools)
	debugParse(vendor, text2, req.Tools, c2)
	if len(c2) == 0 {
		return visible, nil, usage, nil
	}
	return v2, c2, usage, nil
}

// looksLikeToolAttempt reports whether a reply was meant as a tool call.
func looksLikeToolAttempt(reply string) bool {
	return strings.Contains(reply, "```tool") ||
		(strings.Contains(reply, "```json") && strings.Contains(reply, `"name"`) && strings.Contains(reply, `"input"`))
}

// toolCallProblem names why the fenced call did not parse (best effort), so the
// model can fix the actual mistake.
func toolCallProblem(reply string) string {
	m := strings.Index(reply, "```")
	if m < 0 {
		return "no tool block found"
	}
	b := strings.IndexByte(reply[m:], '{')
	if b < 0 {
		return "no JSON object in the tool block"
	}
	body := reply[m+b:]
	if c := strings.LastIndex(body, "```"); c > 0 {
		body = body[:c]
	}
	var v any
	if err := json.Unmarshal([]byte(strings.TrimSpace(body)), &v); err != nil {
		return "invalid JSON: " + err.Error()
	}
	return "the object is not of the form {\"name\":...,\"input\":{...}}"
}

func malformedCallNudge(reply string) string {
	return "Your previous tool call could not be parsed (" + toolCallProblem(reply) + "), so it was NOT executed.\n" +
		"Re-send the same tool call now as exactly one fenced block containing ONE valid JSON object: " +
		"{\"name\":\"<tool>\",\"input\":{...}} with every brace closed, double quotes inside strings escaped as \\\" " +
		"and line breaks inside strings written as \\n. Output only the tool block."
}

// cliComplete runs one non-streaming turn: invoke the CLI, pull a tool call out
// of the reply (tool protocol), and assemble the assistant message.
func cliComplete(ctx context.Context, vendor string, invoke cliInvoke, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	visible, calls, usage, err := invokeAndParse(ctx, vendor, invoke, req)
	if err != nil {
		return llm.Message{}, "", usage, err // keep spend of a failed call metered
	}
	var blocks []llm.ContentBlock
	if strings.TrimSpace(visible) != "" {
		blocks = append(blocks, llm.TextBlock(visible))
	}
	stop := "end_turn"
	if len(calls) > 0 {
		blocks = append(blocks, calls...)
		stop = "tool_use"
	}
	if len(blocks) == 0 { // never hand back an empty turn
		blocks = append(blocks, llm.TextBlock(""))
	}
	return llm.Message{Role: llm.RoleAssistant, Content: blocks}, stop, usage, nil
}

// cliStream runs the same single CLI round-trip (the CLIs have no partial-
// handoff mode usable as a bare model) and replays the result as the normalized
// event sequence the harness accumulator expects.
func cliStream(ctx context.Context, vendor string, invoke cliInvoke, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		visible, calls, usage, err := invokeAndParse(ctx, vendor, invoke, req)
		if err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		stop := "end_turn"
		if len(calls) > 0 {
			stop = "tool_use"
		}
		if !yield(llm.StreamEvent{Type: llm.SEMessageStart}, nil) {
			return
		}
		if strings.TrimSpace(visible) != "" {
			if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: visible}, nil) {
				return
			}
		}
		// One start + input pair per call; each next start (or the message delta
		// below) is what makes the harness dispatch the call before it.
		for _, tool := range calls {
			if !yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: tool.ID, ToolName: tool.Name}, nil) {
				return
			}
			if !yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: string(tool.Input)}, nil) {
				return
			}
		}
		// message_delta carries the stop reason and usage; a following non-tool
		// event is what makes the harness dispatch a pending tool, so it must
		// come after the tool events above.
		if !yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: stop, Usage: usage}, nil) {
			return
		}
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

// debugParse logs the offered tool names and the parse outcome when
// ARTEX_CLAUDECLI_DEBUG is set (the flag covers both subscription CLIs).
func debugParse(vendor, reply string, tools []llm.ToolSchema, calls []llm.ContentBlock) {
	if os.Getenv("ARTEX_CLAUDECLI_DEBUG") == "" {
		return
	}
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
	}
	if len(calls) > 0 {
		called := make([]string, len(calls))
		for i, c := range calls {
			called[i] = c.Name
		}
		log.Printf("[%s] offered tools=%v -> tool_use=%v", vendor, names, called)
	} else {
		log.Printf("[%s] offered tools=%v -> text reply (%d bytes)", vendor, names, len(reply))
	}
}

// UsageLimitError reports that a subscription's usage window is exhausted.
type UsageLimitError struct {
	Vendor   string // "claude-cli" / "codex-cli"
	ResetsAt int64  // unix seconds; 0 if unknown
	Detail   string // raw CLI text, for logs only (never in Error())
}

func (e *UsageLimitError) Error() string {
	reset := "unknown"
	if e.ResetsAt > 0 {
		reset = time.Unix(e.ResetsAt, 0).Local().Format("2006-01-02 15:04 MST")
	}
	// Wording is load-bearing: "status 402" drives llmpool failover + breaker,
	// "quota exhausted" drives the task-chain rotation. Keep "rate limit" out.
	return fmt.Sprintf("%s: subscription usage limit reached (status 402: quota exhausted; resets %s)", e.Vendor, reset)
}

// usageLimitError builds a UsageLimitError and logs the raw CLI detail once.
func usageLimitError(vendor string, resetsAt int64, detail string) error {
	e := &UsageLimitError{Vendor: vendor, ResetsAt: resetsAt, Detail: strings.TrimSpace(detail)}
	log.Printf("[%s] %s — cli said: %s", vendor, e.Error(), clipBody(e.Detail))
	return e
}

// isUsageLimitErr reports whether err is (or wraps) a UsageLimitError.
func isUsageLimitErr(err error) bool {
	var u *UsageLimitError
	return errors.As(err, &u)
}

// usageLimitRe matches the phrases the subscription CLIs use when the plan's
// usage is spent. Kept specific so ordinary errors (context length, bad flags)
// are not mistaken for quota exhaustion.
var usageLimitRe = regexp.MustCompile(`(?i)(usage limit|hit your (usage )?limit|(5-hour|five[- ]hour|weekly|session|daily) limit|out of (extra )?usage|usage (cap|quota))`)

func looksLikeUsageLimit(s string) bool { return usageLimitRe.MatchString(s) }

// rateLimitInfo mirrors Claude Code's rate_limit_event payload (subscription
// usage windows). Status is "allowed", "allowed_warning" or "rejected".
type rateLimitInfo struct {
	Status         string `json:"status"`
	ResetsAt       int64  `json:"resetsAt"`
	RateLimitType  string `json:"rateLimitType"`
	UnifiedWindows map[string]struct {
		Utilization float64 `json:"utilization"`
		ResetsAt    int64   `json:"resetsAt"`
		Status      string  `json:"status"`
	} `json:"unifiedWindows"`
}

// debugLog prints the live subscription usage windows when ARTEX_CLAUDECLI_DEBUG
// is set, e.g. "[claude-cli] usage five_hour=21% seven_day=26% status=allowed".
func (ri *rateLimitInfo) debugLog() {
	if os.Getenv("ARTEX_CLAUDECLI_DEBUG") == "" {
		return
	}
	names := make([]string, 0, len(ri.UnifiedWindows))
	for k := range ri.UnifiedWindows {
		names = append(names, k)
	}
	sort.Strings(names)
	var parts []string
	for _, k := range names {
		w := ri.UnifiedWindows[k]
		parts = append(parts, fmt.Sprintf("%s=%.0f%%", k, w.Utilization*100))
	}
	log.Printf("[claude-cli] usage %s status=%s", strings.Join(parts, " "), ri.Status)
}
