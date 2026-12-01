package agent

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// The sample stream from OpenAI's non-interactive-mode docs.
const codexDocSample = `{"type":"thread.started","thread_id":"0199a213-81c0-7800-8aa1-bbab2a035a53"}
{"type":"turn.started"}
{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"bash -lc ls","status":"in_progress"}}
{"type":"item.completed","item":{"id":"item_3","type":"agent_message","text":"Repo contains docs, sdk, and examples directories."}}
{"type":"turn.completed","usage":{"input_tokens":24763,"cached_input_tokens":24448,"output_tokens":122,"reasoning_output_tokens":0}}
`

func TestParseCodexStream_DocSample(t *testing.T) {
	text, usage, err := parseCodexStream([]byte(codexDocSample))
	if err != nil {
		t.Fatal(err)
	}
	if text != "Repo contains docs, sdk, and examples directories." {
		t.Fatalf("text = %q", text)
	}
	// cached tokens are split out of input_tokens (ARTEX/Anthropic convention)
	if usage.InputTokens != 24763-24448 || usage.CacheReadTokens != 24448 || usage.OutputTokens != 122 {
		t.Fatalf("usage = %+v", usage)
	}
}

// A ChatGPT plan out of usage must become the same quota error as claude-cli,
// so the pool fails over to the other vendor.
func TestParseCodexStream_UsageLimit(t *testing.T) {
	for _, line := range []string{
		`{"type":"turn.failed","error":{"message":"You've hit your usage limit. Upgrade to Pro or try again in 2 days 4 hours."}}`,
		`{"type":"error","message":"You've hit your usage limit. Try again later."}`,
	} {
		_, _, err := parseCodexStream([]byte(line))
		if !isUsageLimitErr(err) {
			t.Fatalf("%s -> %v, want UsageLimitError", line, err)
		}
		if !IsQuotaExhaustedMessage(err.Error()) || !regexp.MustCompile(`status 402`).MatchString(err.Error()) {
			t.Fatalf("failover would not trigger on %q", err.Error())
		}
	}
}

// A transient error event followed by a successful reply is not a failure.
func TestParseCodexStream_TransientErrorThenSuccess(t *testing.T) {
	out := `{"type":"error","message":"stream disconnected before completion; reconnecting"}
{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}
{"type":"turn.completed","usage":{"input_tokens":5,"cached_input_tokens":0,"output_tokens":1}}`
	text, _, err := parseCodexStream([]byte(out))
	if err != nil || text != "ok" {
		t.Fatalf("text=%q err=%v", text, err)
	}
}

func TestParseCodexStream_Failures(t *testing.T) {
	if _, _, err := parseCodexStream([]byte(`{"type":"turn.failed","error":{"message":"model not found"}}`)); err == nil || isUsageLimitErr(err) {
		t.Fatalf("turn.failed: %v", err)
	}
	if _, _, err := parseCodexStream([]byte(`{"type":"turn.started"}`)); err == nil {
		t.Fatal("empty turn must error")
	}
}

func TestCodexArgs(t *testing.T) {
	args := codexArgs(Config{Model: DefaultCodexModel}, `C:\tmp\d`, `C:\tmp\d\instructions.md`)
	joined := strings.Join(args, " ")
	for _, want := range []string{"exec", "--json", "--ephemeral", "--skip-git-repo-check", "--ignore-user-config",
		"features.shell_tool=false", "web_search=disabled", "model_instructions_file=C:/tmp/d/instructions.md"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	if slices.Contains(args, "-m") {
		t.Error("default model must not pass -m")
	}
	if args[len(args)-1] != "-" {
		t.Error("prompt must come from stdin ('-')")
	}
	args = codexArgs(Config{Model: "gpt-5-codex", ReasoningEffort: "high"}, "d", "i")
	joined = strings.Join(args, " ")
	if !strings.Contains(joined, "-m gpt-5-codex") || !strings.Contains(joined, "model_reasoning_effort=high") {
		t.Errorf("model/effort not passed: %s", joined)
	}
}

// An npm codex.cmd shim maps to `node <pkg>/bin/codex.js` (never cmd.exe).
func TestCodexEntry_ShimMapsToNode(t *testing.T) {
	dir := t.TempDir()
	shim := filepath.Join(dir, "codex.cmd")
	js := filepath.Join(dir, "node_modules", "@openai", "codex", "bin", "codex.js")
	os.MkdirAll(filepath.Dir(js), 0o755)
	os.WriteFile(shim, []byte("@echo off"), 0o644)
	os.WriteFile(js, []byte("//"), 0o644)
	bin, prefix, err := codexEntry(shim)
	if err != nil {
		t.Skipf("node not available: %v", err)
	}
	if !strings.Contains(strings.ToLower(filepath.Base(bin)), "node") || len(prefix) != 1 || prefix[0] != js {
		t.Fatalf("bin=%q prefix=%v", bin, prefix)
	}
}

// Live round-trip against the real ChatGPT subscription. Gated: set
// CODEX_CLI_PATH (or have codex on PATH and set CODEX_LIVE=1) after `codex login`.
func TestCodexCLILive(t *testing.T) {
	if os.Getenv("CODEX_CLI_PATH") == "" && os.Getenv("CODEX_LIVE") == "" {
		t.Skip("set CODEX_CLI_PATH or CODEX_LIVE=1 to run the live codex-cli test")
	}
	cfg := ConfigFrom("codex-cli", "", "", "", "")
	prov, err := cfg.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	msg, stop, usage, err := prov.Complete(ctx, llm.CompletionRequest{
		System:   []string{"You are a terse assistant."},
		Messages: []llm.Message{llm.UserText("Reply with exactly the word: pong")},
	})
	if err != nil {
		t.Fatalf("text turn: %v", err)
	}
	t.Logf("text turn stop=%q usage=%+v text=%q", stop, usage, msg.Text())
	weather := llm.ToolSchema{Name: "get_weather", Description: "Get the current weather for a city.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []string{"city"}}}
	msg, stop, _, err = prov.Complete(ctx, llm.CompletionRequest{
		System:   []string{"You are a weather assistant. Use the get_weather tool to answer."},
		Tools:    []llm.ToolSchema{weather},
		Messages: []llm.Message{llm.UserText("What's the weather in Paris right now?")},
	})
	if err != nil {
		t.Fatalf("tool turn: %v", err)
	}
	if uses := msg.ToolUses(); stop != "tool_use" || len(uses) != 1 || uses[0].Name != "get_weather" {
		t.Fatalf("want get_weather tool_use, got stop=%q text=%q", stop, msg.Text())
	}
}
