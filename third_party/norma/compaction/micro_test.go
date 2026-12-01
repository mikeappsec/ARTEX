package compaction

import (
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

func manyReadPairs(n int) []llm.Message {
	var msgs []llm.Message
	for i := range n {
		msgs = append(msgs, toolPair("Read", "r"+strconv.Itoa(i), strings.Repeat("y", 200))...)
	}
	return msgs
}

func countCleared(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult && strings.Contains(resultText(b), "cleared") {
				n++
			}
		}
	}
	return n
}

// ARTEX patch: with MicroMinFreeFraction set, MicroCompact waits until clearing
// frees a meaningful share of the context, so a prefix cache is invalidated in a
// few large batches instead of on every turn.
func TestMicroMinFreeFractionBatches(t *testing.T) {
	c := New(Config{ContextWindow: 200000, MicroMinFreeFraction: 0.3}, nil)
	msgs := manyReadPairs(microKeepRecent + 3) // 3 clearable results of 200 chars (~66 tok)
	if _, changed := c.microCompact(msgs, 1000); changed {
		t.Fatal("clearing ~66 of 1000 tokens is below the 30% batch threshold; history must be untouched")
	}
	out, changed := c.microCompact(msgs, 200)
	if !changed || countCleared(out) != 3 {
		t.Fatalf("clearing ~66 of 200 tokens clears the batch (changed=%v cleared=%d)", changed, countCleared(out))
	}
	// Fraction 0 keeps upstream behaviour regardless of size.
	c0 := New(Config{ContextWindow: 200000}, nil)
	if _, changed := c0.microCompact(msgs, 1_000_000); !changed {
		t.Fatal("MicroMinFreeFraction 0 must clear whenever anything is clearable")
	}
}

// ARTEX patch: host tools listed in ExtraCompactableTools are cleared like the
// built-in ones; others are left alone.
func TestMicroExtraCompactableTools(t *testing.T) {
	var msgs []llm.Message
	for i := range microKeepRecent + 2 {
		msgs = append(msgs, toolPair("node_detail", "n"+strconv.Itoa(i), strings.Repeat("y", 200))...)
	}
	if _, changed := New(Config{ContextWindow: 200000}, nil).microCompact(msgs, 0); changed {
		t.Fatal("an unlisted host tool must not be cleared")
	}
	out, changed := New(Config{ContextWindow: 200000, ExtraCompactableTools: []string{"node_detail"}}, nil).microCompact(msgs, 0)
	if !changed || countCleared(out) != 2 {
		t.Fatalf("listed host tool should be cleared beyond the kept window (changed=%v cleared=%d)", changed, countCleared(out))
	}
}

func TestMicroExactlyKeepRecentNoChange(t *testing.T) {
	c := New(Config{ContextWindow: 200000}, nil)
	msgs := manyReadPairs(microKeepRecent) // exactly the kept window
	out, changed := c.microCompact(msgs, 0)
	if changed || countCleared(out) != 0 {
		t.Fatalf("with exactly %d results nothing should clear (changed=%v cleared=%d)", microKeepRecent, changed, countCleared(out))
	}
}

func TestMicroClearsOldestBeyondWindow(t *testing.T) {
	c := New(Config{ContextWindow: 200000}, nil)
	for _, extra := range []int{1, 3, 7} {
		msgs := manyReadPairs(microKeepRecent + extra)
		out, changed := c.microCompact(msgs, 0)
		if !changed {
			t.Fatalf("extra=%d: expected a change", extra)
		}
		if got := countCleared(out); got != extra {
			t.Fatalf("extra=%d: cleared=%d, want %d (all but the last %d)", extra, got, extra, microKeepRecent)
		}
		// The most recent microKeepRecent results must be intact.
		if strings.Contains(resultText(out[len(out)-1].Content[0]), "cleared") {
			t.Fatalf("extra=%d: most-recent result was wrongly cleared", extra)
		}
	}
}

func TestMicroNoCompactableNoChange(t *testing.T) {
	c := New(Config{ContextWindow: 200000}, nil)
	var msgs []llm.Message
	for i := range 10 {
		msgs = append(msgs, toolPair("Agent", "a"+strconv.Itoa(i), strings.Repeat("y", 500))...)
	}
	if _, changed := c.microCompact(msgs, 0); changed {
		t.Fatal("no compactable tools → no change")
	}
}

func TestMicroIdempotent(t *testing.T) {
	c := New(Config{ContextWindow: 200000}, nil)
	msgs := manyReadPairs(microKeepRecent + 3)
	out1, changed1 := c.microCompact(msgs, 0)
	if !changed1 {
		t.Fatal("first pass should change")
	}
	out2, changed2 := c.microCompact(out1, 0)
	if changed2 {
		t.Fatal("second pass should be a no-op (already cleared)")
	}
	if countCleared(out1) != countCleared(out2) {
		t.Fatal("idempotence violated")
	}
}

func TestMicroPreservesSiblingBlocks(t *testing.T) {
	c := New(Config{ContextWindow: 200000}, nil)
	// Target result (oldest) lives in a message alongside a text block.
	msgs := []llm.Message{
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "t0", Name: "Read"}}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.TextBlock("KEEP ME"),
			llm.ToolResultText("t0", strings.Repeat("z", 500), false),
		}},
	}
	msgs = append(msgs, manyReadPairs(microKeepRecent)...) // push t0 out of the keep window
	out, changed := c.microCompact(msgs, 0)
	if !changed {
		t.Fatal("expected a change")
	}
	sib := out[1].Content
	if len(sib) != 2 || sib[0].Text != "KEEP ME" {
		t.Fatalf("sibling text block not preserved: %+v", sib)
	}
	if !strings.Contains(resultText(sib[1]), "cleared") {
		t.Fatal("target result should be cleared")
	}
}

func TestMicroKeepsRecentToolResult(t *testing.T) {
	c := New(Config{ContextWindow: 200000}, nil)
	msgs := manyReadPairs(microKeepRecent + 1)
	out, _ := c.microCompact(msgs, 0)
	// Only the oldest (r0) result is cleared; r1..r5 stay.
	if !strings.Contains(resultText(out[1].Content[0]), "cleared") {
		t.Fatal("oldest (r0) should be cleared")
	}
	for i := 1; i <= microKeepRecent; i++ {
		resultMsg := out[2*i+1] // each pair is [tool_use, tool_result]
		if strings.Contains(resultText(resultMsg.Content[0]), "cleared") {
			t.Fatalf("recent result r%d should be intact", i)
		}
	}
}

func TestMicroMultipleResultsInOneMessage(t *testing.T) {
	c := New(Config{ContextWindow: 200000}, nil)
	// Parallel tool_use then one user message carrying both results.
	msgs := []llm.Message{
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "a", Name: "Read"},
			{Type: llm.BlockToolUse, ID: "b", Name: "Grep"},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultText("a", strings.Repeat("y", 300), false),
			llm.ToolResultText("b", strings.Repeat("y", 300), false),
		}},
	}
	msgs = append(msgs, manyReadPairs(microKeepRecent)...) // push a,b out of the window
	out, changed := c.microCompact(msgs, 0)
	if !changed {
		t.Fatal("expected a change")
	}
	both := out[1].Content
	if !strings.Contains(resultText(both[0]), "cleared") || !strings.Contains(resultText(both[1]), "cleared") {
		t.Fatalf("both old results in the shared message should be cleared: %+v", both)
	}
}

// A compactable tool_use whose result is still within the recent window must not
// be cleared even if OTHER (older) compactable results exist.
func TestMicroRecentWindowProtectsByToolNotMessage(t *testing.T) {
	c := New(Config{ContextWindow: 200000}, nil)
	msgs := manyReadPairs(microKeepRecent + 2)
	out, _ := c.microCompact(msgs, 0)
	if got := countCleared(out); got != 2 {
		t.Fatalf("cleared=%d, want 2 (only the two oldest)", got)
	}
}
