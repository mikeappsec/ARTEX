package agent

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// roleBase mimics an ARTEX role template: a long, run-independent block. The
// unique lead keeps each test's learned prefix in its own family.
func roleBase(lead string) string {
	var b strings.Builder
	b.WriteString(lead + "\n\n")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&b, "Rule %d: verify every claim against live evidence before recording it, and never act outside the declared scope.\n\n", i)
	}
	return b.String()
}

func TestSharedSystemSplitConverges(t *testing.T) {
	base := roleBase("FAMILY-A worker template")
	run := func(n int) string { // per-run tail, like a worker's run dir + intent
		return base + fmt.Sprintf("Artifacts go to C:/runs/run-%d/\n\nIntent %d: probe host-%d.example", n, n, n)
	}
	sh1, r1 := sharedSystemSplit(run(1))
	sh2, r2 := sharedSystemSplit(run(2))
	sh3, r3 := sharedSystemSplit(run(3))
	sh4, _ := sharedSystemSplit(run(4))
	if sh1+r1 != run(1) || sh2+r2 != run(2) || sh3+r3 != run(3) {
		t.Fatal("split must be lossless")
	}
	if sh3 != sh2 || sh4 != sh3 {
		t.Fatal("shared prefix must be stable from run 2 on (that is what makes it cacheable)")
	}
	if !strings.HasPrefix(base, strings.TrimRight(sh3, "\n")) || len(sh3) < len(base)-200 {
		t.Fatalf("shared part should be (about) the whole role base: %d of %d chars", len(sh3), len(base))
	}
	if strings.Contains(sh3, "run-3") || !strings.Contains(r3, "Intent 3") {
		t.Fatal("per-run tail leaked into the shared part")
	}
}

// One unusual run narrows the learned prefix; once runs agree on more again for
// widenAfterRuns in a row, it widens back instead of staying short for good.
func TestSharedSystemSplitWidensAgain(t *testing.T) {
	base := roleBase("FAMILY-W worker template")
	taskWide := strings.Repeat("Task constraint: stay on the staging hosts only. ", 40) + "\n\n"
	normal := func(n int) string { return base + taskWide + fmt.Sprintf("Intent %d: probe host-%d", n, n) }
	outlier := base + "Different constraints for another task.\n\nIntent 99"

	sharedSystemSplit(normal(1))
	sh, _ := sharedSystemSplit(normal(2))
	if !strings.Contains(sh, "Task constraint") {
		t.Fatal("task-wide block should be learned as shared")
	}
	sh, _ = sharedSystemSplit(outlier)
	if strings.Contains(sh, "Task constraint") {
		t.Fatal("an outlier narrows the shared prefix")
	}
	var widened bool
	for n := 3; n < 3+widenAfterRuns+1; n++ {
		if sh, _ = sharedSystemSplit(normal(n)); strings.Contains(sh, "Task constraint") {
			widened = true
			break
		}
	}
	if !widened {
		t.Fatalf("shared prefix never widened back after %d agreeing runs", widenAfterRuns)
	}
}

// Two interleaved tasks must not flip the learned prefix on every run (each
// flip is a cache write): it settles on what they share.
func TestSharedSystemSplitInterleavedStable(t *testing.T) {
	base := roleBase("FAMILY-I worker template")
	a := func(n int) string { return base + "Task A constraints\n\n" + fmt.Sprintf("Intent %d", n) }
	b := func(n int) string { return base + "Task B constraints\n\n" + fmt.Sprintf("Intent %d", n) }
	var shares []string
	for n := 0; n < 8; n++ {
		p := a(n)
		if n%2 == 1 {
			p = b(n)
		}
		sh, _ := sharedSystemSplit(p)
		shares = append(shares, sh)
	}
	for i := 2; i < len(shares); i++ {
		if shares[i] != shares[1] {
			t.Fatalf("shared prefix flipped at run %d", i)
		}
	}
}

func TestSharedSystemSplitSmallPromptUntouched(t *testing.T) {
	if sh, rest := sharedSystemSplit("short prompt"); sh != "" || rest != "short prompt" {
		t.Fatal("prompts below the cacheable minimum are not split")
	}
}

func TestBuildFreshTurnPlacement(t *testing.T) {
	base := roleBase("FAMILY-B planner template")
	mk := func(n int) llm.CompletionRequest {
		return llm.CompletionRequest{
			System: []string{base + fmt.Sprintf("Run-specific goal %d", n), "DYNAMIC-BLOCK"}, DynamicBoundary: 1,
			Tools:    []llm.ToolSchema{{Name: "Bash", Description: "run a command"}},
			Messages: []llm.Message{llm.UserText(fmt.Sprintf("hello %d", n))},
		}
	}
	buildFreshTurn(mk(1)) // seed
	sys2, user2 := buildFreshTurn(mk(2))
	sys3, user3 := buildFreshTurn(mk(3))
	if sys2 != sys3 {
		t.Fatal("system prompt must be byte-identical across runs (else no cross-session cache hit)")
	}
	for _, want := range []string{"Rule 59", "# Available tools", "## Bash"} {
		if !strings.Contains(sys3, want) {
			t.Errorf("system prompt missing %q", want)
		}
	}
	for _, want := range []string{"Run-specific goal 3", "hello 3", "DYNAMIC-BLOCK", "(continued)"} {
		if !strings.Contains(user3, want) {
			t.Errorf("first user message missing %q", want)
		}
	}
	if strings.Contains(user3, "Rule 10:") || strings.Contains(sys3, "goal 3") {
		t.Error("shared and per-run content are in the wrong places")
	}
	_ = user2
}

// Live: three NEW conversations (different session ids) of the same agent type
// with different per-run tails. From the third on, the shared instructions and
// tool catalogue must be read from the cache instead of written. Gated.
func TestClaudeCLICrossSessionCacheLive(t *testing.T) {
	bin := os.Getenv("CLAUDE_CLI_PATH")
	if bin == "" {
		t.Skip("set CLAUDE_CLI_PATH to run the live cross-session cache test")
	}
	cfg := ConfigFrom("claude-cli", "claude-opus-4-8", "", "", "")
	cfg.CLIPath = bin
	prov, err := cfg.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	lead := "FAMILY-LIVE " + newUUID() // fresh family so earlier runs don't interfere
	base := roleBase(lead) + strings.Repeat("Always prefer non-destructive checks and keep the request rate low. ", 300)
	tool := llm.ToolSchema{Name: "probe_host", Description: "Probe one in-scope host.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"host": map[string]any{"type": "string"}}}}
	var last llm.Usage
	for n := 1; n <= 3; n++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		ctx = transcript.WithSessionID(ctx, "xsess-"+newUUID()) // a NEW conversation each time
		_, _, us, err := prov.Complete(ctx, llm.CompletionRequest{
			System:   []string{base + fmt.Sprintf("\n\nYour run %d intent: reply with just the word done.", n)},
			Tools:    []llm.ToolSchema{tool},
			Messages: []llm.Message{llm.UserText("Start.")},
		})
		cancel()
		if err != nil {
			t.Fatalf("run %d: %v", n, err)
		}
		t.Logf("new conversation %d: %+v", n, us)
		last = us
	}
	if last.CacheReadTokens < 3000 {
		t.Errorf("third new conversation should read the shared system+tools from cache, got %+v", last)
	}
}
