package agent

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

func TestIsSupportCall(t *testing.T) {
	inSession := transcript.WithSessionID(context.Background(), "exp1-compactor")
	digest := llm.CompletionRequest{Thinking: "disabled", Messages: []llm.Message{llm.UserText("compress")}}
	if !isSupportCall(inSession, digest) {
		t.Fatal("a tool-less, thinking-off request in a session is a support call")
	}
	// The intercept approval judge: same shape, but no session id. It decides
	// scope, so it must stay on the profile's model.
	if isSupportCall(context.Background(), digest) {
		t.Fatal("a call outside any session (the intercept judge) is not a support call")
	}
	withTools := digest
	withTools.Tools = []llm.ToolSchema{{Name: "Bash"}}
	if isSupportCall(inSession, withTools) {
		t.Fatal("a request with tools is an agent turn")
	}
	thinking := digest
	thinking.Thinking = ""
	if isSupportCall(inSession, thinking) {
		t.Fatal("a request that keeps thinking is an agent turn")
	}
}

func TestBaseArgsAndOutputCap(t *testing.T) {
	p := &claudeCLIProvider{cfg: Config{Model: "claude-opus-4-8", ReasoningEffort: "high"}}
	run := p.agentRun(llm.CompletionRequest{MaxTokens: 1024})
	if run.maxOut != minOutputCap {
		t.Fatalf("small caps are raised to %d so thinking cannot starve the answer, got %d", minOutputCap, run.maxOut)
	}
	if run = p.agentRun(llm.CompletionRequest{MaxTokens: 32768}); run.maxOut != 32768 {
		t.Fatalf("request cap should pass through, got %d", run.maxOut)
	}
	args := baseArgs(run)
	if i := slices.Index(args, "--model"); i < 0 || args[i+1] != "claude-opus-4-8" {
		t.Fatalf("model flag missing: %v", args)
	}
	if i := slices.Index(args, "--effort"); i < 0 || args[i+1] != "high" {
		t.Fatalf("effort flag missing: %v", args)
	}
	if slices.Contains(baseArgs(cliRun{model: "sonnet"}), "--effort") {
		t.Fatal("no effort flag when none is set")
	}
}

func TestIsCLIAPIError(t *testing.T) {
	if !isCLIAPIError("  API Error: Sonnet's safeguards flagged this message") {
		t.Fatal("the CLI's API error notice must be recognised")
	}
	if isCLIAPIError("Summary: the API Error page on /login leaks a stack trace") {
		t.Fatal("a reply that merely mentions an API error is not one")
	}
}

func TestEnvWithout(t *testing.T) {
	got := envWithout([]string{"A=1", "AB=2", "B=3", "C=4"}, "A", "C")
	if strings.Join(got, ",") != "AB=2,B=3" {
		t.Fatalf("got %v", got)
	}
}

// Live: a support call runs on the support model, writes nothing to the prompt
// cache and still answers. Gated on CLAUDE_CLI_PATH.
func TestClaudeCLISupportCallLive(t *testing.T) {
	bin := os.Getenv("CLAUDE_CLI_PATH")
	if bin == "" {
		t.Skip("set CLAUDE_CLI_PATH to run the live claude-cli support-call test")
	}
	cfg := ConfigFrom("claude-cli", "claude-opus-4-8", "", "", "")
	cfg.CLIPath = bin
	prov, err := cfg.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ctx = transcript.WithSessionID(ctx, "exp0-compactor")
	msg, _, usage, err := prov.Complete(ctx, llm.CompletionRequest{
		System:   []string{"Summarize the user's text in at most five words."},
		Thinking: "disabled",
		Messages: []llm.Message{llm.UserText("Port 443 runs nginx 1.25 with TLS 1.3; port 22 runs OpenSSH 9.6.")},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("reply=%q usage=%+v", msg.Text(), usage)
	if strings.TrimSpace(msg.Text()) == "" {
		t.Fatal("support call returned no text")
	}
	if usage.CacheWriteTokens != 0 {
		t.Errorf("support call wrote %d tokens to the prompt cache; caching should be off", usage.CacheWriteTokens)
	}
}
