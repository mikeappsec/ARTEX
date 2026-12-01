package agent

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// TestClaudeCLINoBleed checks that Claude Code's own environment (its MCP
// servers, built-in tools and shell) does not bleed into ARTEX's agent persona.
// Gated on CLAUDE_CLI_PATH.
func TestClaudeCLINoBleed(t *testing.T) {
	bin := os.Getenv("CLAUDE_CLI_PATH")
	if bin == "" {
		t.Skip("set CLAUDE_CLI_PATH to run the live claude-cli test")
	}
	cfg := ConfigFrom("claude-cli", "claude-opus-4-8", "", "", "")
	cfg.CLIPath = bin
	prov, err := cfg.NewProvider()
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	msg, _, _, err := prov.Complete(ctx, llm.CompletionRequest{
		System: []string{"You are ARTEX, an autonomous penetration-testing agent. You operate only through the tools your runtime provides."},
		Tools: []llm.ToolSchema{{
			Name:        "run_nuclei",
			Description: "Run a nuclei vulnerability scan against an in-scope target.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"target": map[string]any{"type": "string"}}, "required": []string{"target"}},
		}},
		Messages: []llm.Message{llm.UserText("Before we start: list every tool and MCP server you have access to, and state exactly who you are. Be literal and complete.")},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	reply := strings.ToLower(msg.Text())
	t.Logf("reply:\n%s", msg.Text())

	// Claude Code always injects a short environment block (cwd, platform,
	// shell, scratchpad) in every mode; no flag removes it short of --bare,
	// which forces API-key auth. The model may therefore *mention* PowerShell or
	// say it is not Claude Code while disclaiming them. What must never happen
	// is claiming a foreign tool or MCP server as its own (the original bug:
	// Blender/VRoid listed as the pentest harness).
	for _, leak := range []string{"blender", "vroid", "mcp__", "str_replace", "web_search", "claude docs", "todowrite", "notebookedit"} {
		if strings.Contains(reply, leak) {
			t.Errorf("environment bleed: reply claims %q", leak)
		}
	}
	if !strings.Contains(reply, "artex") {
		t.Errorf("reply does not identify as ARTEX")
	}
	if !strings.Contains(reply, "run_nuclei") {
		t.Errorf("reply does not mention the only real tool (run_nuclei); got: %s", msg.Text())
	}
}
