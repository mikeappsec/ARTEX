// Command claude-relay exposes this host's `claude` CLI over an authenticated
// HTTP endpoint, so a remote ARTEX whose own network cannot reach Anthropic can
// drive the operator's Claude subscription through it.
//
// Run it on the machine that HOLDS the subscription (where `claude` is logged in
// and can reach Anthropic). Publish it only through a tunnel — e.g.
// `ngrok http 8799` — and point the remote ARTEX at the tunnel URL with
// ARTEX_CLAUDE_RELAY_URL + ARTEX_CLAUDE_RELAY_TOKEN. The bearer token is the sole
// gate. See RUNNING.md ("Relaying the Claude subscription to another machine").
//
//	CLAUDE_RELAY_ADDR     listen address (default 127.0.0.1:8799)
//	CLAUDE_RELAY_TOKEN    shared bearer token (required)
//	CLAUDE_RELAY_WORKDIR  stable per-session working dirs (default: OS temp)
//	CLAUDE_CLI_PATH       override `claude` location (else PATH)
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/Autumn-27/artex/agent"
)

func main() {
	addr := os.Getenv("CLAUDE_RELAY_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8799"
	}
	token := os.Getenv("CLAUDE_RELAY_TOKEN")
	if token == "" {
		log.Fatal("claude-relay: set CLAUDE_RELAY_TOKEN (the shared bearer token)")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := agent.ServeClaudeRelay(ctx, addr, token); err != nil {
		log.Fatalf("claude-relay: %v", err)
	}
}
