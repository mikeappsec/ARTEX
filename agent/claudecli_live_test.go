package agent

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// TestClaudeCLILive exercises the real Claude Code binary against the operator's
// subscription. It is skipped unless CLAUDE_CLI_PATH points at the binary, so it
// never runs (or spends subscription usage) in ordinary CI.
func TestClaudeCLILive(t *testing.T) {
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

	// 1) Plain-text turn.
	msg, stop, usage, err := prov.Complete(ctx, llm.CompletionRequest{
		System:   []string{"You are a terse assistant."},
		Messages: []llm.Message{llm.UserText("Reply with exactly the word: pong")},
	})
	if err != nil {
		t.Fatalf("text Complete: %v", err)
	}
	t.Logf("text turn stop=%q usage=%+v text=%q", stop, usage, msg.Text())
	if stop != "end_turn" {
		t.Errorf("want stop end_turn, got %q", stop)
	}
	if msg.Text() == "" {
		t.Error("empty text reply")
	}

	// 2) Tool-call turn: a weather tool the model should choose to call.
	weather := llm.ToolSchema{
		Name:        "get_weather",
		Description: "Get the current weather for a city.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"city": map[string]any{"type": "string"}},
			"required":   []string{"city"},
		},
	}
	msg, stop, _, err = prov.Complete(ctx, llm.CompletionRequest{
		System:   []string{"You are a weather assistant. Use the get_weather tool to answer."},
		Tools:    []llm.ToolSchema{weather},
		Messages: []llm.Message{llm.UserText("What's the weather in Paris right now?")},
	})
	if err != nil {
		t.Fatalf("tool Complete: %v", err)
	}
	var toolUse *llm.ContentBlock
	for i := range msg.Content {
		if msg.Content[i].Type == llm.BlockToolUse {
			toolUse = &msg.Content[i]
		}
	}
	if toolUse == nil {
		t.Fatalf("expected a tool_use block, got stop=%q content=%q", stop, msg.Text())
	}
	t.Logf("tool turn stop=%q name=%q input=%s", stop, toolUse.Name, string(toolUse.Input))
	if stop != "tool_use" || toolUse.Name != "get_weather" {
		t.Errorf("want tool_use/get_weather, got %q/%q", stop, toolUse.Name)
	}
	var in map[string]any
	if json.Unmarshal(toolUse.Input, &in) != nil || in["city"] == nil {
		t.Errorf("tool input missing city: %s", string(toolUse.Input))
	}
}
