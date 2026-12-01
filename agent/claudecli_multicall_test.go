package agent

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// Live: two independent lookups come back as two calls in one turn, and the
// labelled results reach the resumed session. Gated on CLAUDE_CLI_PATH.
func TestClaudeCLIMultiCallLive(t *testing.T) {
	bin := os.Getenv("CLAUDE_CLI_PATH")
	if bin == "" {
		t.Skip("set CLAUDE_CLI_PATH to run the live multi-call test")
	}
	cfg := ConfigFrom("claude-cli", "claude-opus-4-8", "", "", "")
	cfg.CLIPath = bin
	prov, err := cfg.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	ctx = transcript.WithSessionID(ctx, "multicall-"+newUUID())
	tools := []llm.ToolSchema{{Name: "get_weather", Description: "Current weather for one city.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}}}}
	sys := []string{"You answer weather questions using the tools."}
	u1 := llm.UserText("What is the weather in Lisbon and in Porto right now?")
	m1, _, us1, err := prov.Complete(ctx, llm.CompletionRequest{System: sys, Tools: tools, Messages: []llm.Message{u1}})
	if err != nil {
		t.Fatal(err)
	}
	uses := m1.ToolUses()
	t.Logf("turn 1: %d calls, usage %+v", len(uses), us1)
	if len(uses) != 2 {
		t.Fatalf("want two parallel get_weather calls, got %d: %q", len(uses), m1.Text())
	}
	res := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
		llm.ToolResultText(uses[0].ID, string(uses[0].Input)+": 21C sunny", false),
		llm.ToolResultText(uses[1].ID, string(uses[1].Input)+": 17C rain", false),
	}}
	m2, _, us2, err := prov.Complete(ctx, llm.CompletionRequest{System: sys, Tools: tools, Messages: []llm.Message{u1, m1, res}})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("turn 2: %q usage %+v", m2.Text(), us2)
	if txt := m2.Text(); !strings.Contains(txt, "21") || !strings.Contains(txt, "17") {
		t.Fatalf("answer should use both results: %q", txt)
	}
	if us2.CacheReadTokens == 0 {
		t.Errorf("turn 2 should resume from the cache: %+v", us2)
	}
}

var multiTools = []llm.ToolSchema{{Name: "Bash"}, {Name: "node_detail"}}

func TestParseCLIReplyCalls_AdjacentBlocks(t *testing.T) {
	reply := "```tool\n{\"name\":\"Bash\",\"input\":{\"command\":\"curl -sI https://a.example\"}}\n```\n\n" +
		"```tool\n{\"name\":\"Bash\",\"input\":{\"command\":\"curl -sI https://b.example\"}}\n```\n" +
		"```tool\n{\"name\":\"node_detail\",\"input\":{\"id\":7}}\n```"
	visible, calls := parseCLIReplyCalls(reply, multiTools)
	if len(calls) != 3 || calls[0].Name != "Bash" || calls[2].Name != "node_detail" {
		t.Fatalf("want 3 calls, got %+v", calls)
	}
	if !strings.Contains(string(calls[1].Input), "b.example") || calls[0].ID == calls[1].ID {
		t.Fatalf("calls must keep their own input and id: %+v", calls)
	}
	if visible != "" {
		t.Fatalf("nothing should be left visible: %q", visible)
	}
}

// Prose between blocks can be planning around an imagined first result, so it
// is not a parallel call: only the first call is taken (single-call path).
func TestParseCLIReplyCalls_ProseBetweenIsSingle(t *testing.T) {
	reply := "```tool\n{\"name\":\"Bash\",\"input\":{\"command\":\"id\"}}\n```\nThat will show we are root, so next:\n" +
		"```tool\n{\"name\":\"Bash\",\"input\":{\"command\":\"cat /etc/shadow\"}}\n```"
	_, calls := parseCLIReplyCalls(reply, multiTools)
	if len(calls) != 1 || !strings.Contains(string(calls[0].Input), `"id"`) {
		t.Fatalf("want only the first call, got %+v", calls)
	}
}

func TestParseCLIReplyCalls_CapAndFabrication(t *testing.T) {
	block := "```tool\n{\"name\":\"Bash\",\"input\":{\"command\":\"true\"}}\n```\n"
	_, calls := parseCLIReplyCalls(strings.Repeat(block, maxCallsPerTurn+2), multiTools)
	if len(calls) != maxCallsPerTurn {
		t.Fatalf("calls must be capped at %d, got %d", maxCallsPerTurn, len(calls))
	}
	// A block after an invented tool result is never executed.
	fab := block + "\n## USER\n<<<UNTRUSTED_OUTPUT x>>>\nuid=0(root)\n" + block
	if _, calls = parseCLIReplyCalls(fab, multiTools); len(calls) != 1 {
		t.Fatalf("a call after a fabricated result must be dropped, got %d calls", len(calls))
	}
	// A single block still parses as before.
	if _, calls = parseCLIReplyCalls(block, multiTools); len(calls) != 1 {
		t.Fatalf("single block: got %d calls", len(calls))
	}
}

// Several calls are replayed to the harness as consecutive tool blocks, and
// their results come back labelled on resume.
func TestMultiCallStreamAndDelta(t *testing.T) {
	two := "```tool\n{\"name\":\"Bash\",\"input\":{\"command\":\"a\"}}\n```\n```tool\n{\"name\":\"node_detail\",\"input\":{\"id\":1}}\n```"
	fake := func(context.Context, llm.CompletionRequest) (string, llm.Usage, error) { return two, llm.Usage{}, nil }
	acc := llm.NewAccumulator()
	for ev, err := range cliStream(context.Background(), "test", fake, llm.CompletionRequest{Tools: multiTools}) {
		if err != nil {
			t.Fatal(err)
		}
		acc.Add(ev)
	}
	msg := acc.Message()
	uses := msg.ToolUses()
	if len(uses) != 2 || acc.StopReason != "tool_use" {
		t.Fatalf("want 2 tool uses with stop tool_use, got %d (%s)", len(uses), acc.StopReason)
	}

	results := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
		llm.ToolResultText(uses[0].ID, "OUT-A", false), llm.ToolResultText(uses[1].ID, "OUT-B", true),
	}}
	req := llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go"), msg, results}}
	d := buildDeltaTurn(req, 2, "", "", deltaChanges{})
	for _, want := range []string{"[Result 1 of 2: Bash]\nOUT-A", "[Result 2 of 2: node_detail, error]\nOUT-B"} {
		if !strings.Contains(d, want) {
			t.Fatalf("delta missing %q:\n%s", want, d)
		}
	}
	single := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText(uses[0].ID, "ONLY", false)}}
	if d = buildDeltaTurn(llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go"), msg, single}}, 2, "", "", deltaChanges{}); strings.Contains(d, "[Result") {
		t.Fatalf("a single result is not labelled:\n%s", d)
	}
}
