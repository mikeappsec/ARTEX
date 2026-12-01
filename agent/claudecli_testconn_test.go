package agent

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestClaudeCLITestConnection exercises the exact server path used by the LLM
// profile "Test connection" button and by engine startup: ConfigFrom ->
// TestConnection -> agentcore.Run over the streaming harness and this package's
// Stream() implementation. Gated on CLAUDE_CLI_PATH so it never runs in CI.
func TestClaudeCLITestConnection(t *testing.T) {
	bin := os.Getenv("CLAUDE_CLI_PATH")
	if bin == "" {
		t.Skip("set CLAUDE_CLI_PATH to run the live claude-cli test")
	}
	// Mirror the stored profile: format=claude-cli, model=claude-opus-4-8,
	// streaming on, no key, no base URL.
	cfg := ConfigFrom("claude-cli", "claude-opus-4-8", "", "", "")
	cfg.CLIPath = bin
	cfg.Stream = true

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	lat, reply, err := TestConnection(ctx, cfg)
	if err != nil {
		t.Fatalf("TestConnection failed: %v", err)
	}
	t.Logf("TestConnection OK: latency=%s reply=%q", lat, reply)
	if reply == "" {
		t.Error("empty reply from TestConnection")
	}
}
