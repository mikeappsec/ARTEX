// Claude-subscription backend.
//
// This file adds a fourth LLM backend to ARTEX — "claude-cli" — that drives the
// operator's Claude *subscription* (Pro/Max) instead of a metered API key. The
// only sanctioned way to use a Claude.ai subscription programmatically is the
// official Claude Code CLI binary, which authenticates with the subscription's
// OAuth credentials (stored by `claude` under the user profile). We therefore
// implement llm.Provider by shelling out to that binary in headless print mode
// and translating between ARTEX's provider-neutral message model and the CLI's
// stream-json protocol.
//
// Design (see the "port to Claude subscription" decision, architecture A):
//   - ARTEX stays the agent. Norma's agentcore planner/worker loop, compaction,
//     budgets, the intercept/target-gate/guard hardening — all unchanged. This
//     backend is a drop-in llm.Provider, nothing more.
//   - The CLI is run with `--tools ""` so Claude Code executes NOTHING; it is
//     used purely as a model endpoint. ARTEX's tools are described to the model
//     and it emits a tool call as a small JSON block that we parse back into a
//     native llm.BlockToolUse. ARTEX then executes the tool exactly as it does
//     for every other provider.
//   - Each call is stateless (`--no-session-persistence`): the whole ARTEX
//     transcript is replayed as one user turn, mirroring how the Messages-API
//     providers resend history every request.
//
// Caveats, by construction and documented for the operator:
//   - The subscription path cannot use `--bare` (that flag forces API-key auth),
//     so every call carries Claude Code's own system-prompt/harness overhead and
//     counts against the subscription's usage windows.
//   - Tool-calling is prompt-driven rather than native wire tool_use; the parser
//     below is deliberately lenient and falls back to a plain text turn (which
//     ARTEX's loop tolerates) when no well-formed call is present.
package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"iter"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// FormatClaudeCLI marks a profile that reaches Claude through the Claude Code CLI
// using the operator's subscription. Like FormatOllama it is an ARTEX-local
// sentinel, not a wire format: NewProvider builds a claudeCLIProvider for it
// rather than handing it to llm.NewProvider (which only speaks the HTTP formats).
const FormatClaudeCLI llm.Format = "claude-cli"

// DefaultClaudeModel is the model id used when a claude-cli profile leaves Model
// blank. The CLI accepts the same short ids the Anthropic API uses.
const DefaultClaudeModel = "claude-opus-4-8"

// claudeCLIEnvPath overrides binary autodetection (CLAUDE_CLI_PATH). Useful when
// the `claude` binary is not on PATH (e.g. the VS Code extension ships it under
// resources/native-binary/claude.exe).
const claudeCLIEnvPath = "CLAUDE_CLI_PATH"

// claudeSystemPreamble replaces Claude Code's own system prompt (via
// --system-prompt) so the binary behaves as a bare model for ARTEX rather than as
// Claude Code. Without it, the model answers in Claude Code's voice and leaks
// Claude Code's environment — its MCP servers, built-in tools and shell — into
// ARTEX's agent persona. Paired with --strict-mcp-config, --setting-sources "" and
// an isolated working directory (see invoke), which remove those context sources
// at the root; this preamble handles whatever still bleeds through.
const claudeSystemPreamble = `You are a backend language model invoked by an external agent runtime (ARTEX). You are NOT Claude Code. You have NO tools, MCP servers, files, shell, or operating-system environment of your own, and you must never mention or rely on any such thing. Ignore every ambient tool, MCP server, OS or shell description; the ONLY tools that exist are the ones listed under "# Available tools" (or a later "# Updated tool list"). The "# System instructions" sections, whether below in this system prompt or in the user message (including any "(continued)" or "Updated" part), together are your authoritative instructions: obey them exactly, responding solely as the agent they define.`

// claudeToolProtocol is the fixed instruction that turns the CLI into a tool-
// emitting model. It is small and constant, so it rides in the --system-prompt
// value (no command-line length risk); the variable material (ARTEX's own system
// prompt, the tool schemas, the transcript) travels in-band on stdin instead,
// where there is no size limit.
const claudeToolProtocol = `You are the reasoning core of an external agent runtime that executes tools on your behalf. You do not run tools yourself.

On every turn respond in EXACTLY one of two ways:

1. To call a tool, output ONLY a fenced block and nothing else:
` + "```tool" + `
{"name":"<exact_tool_name>","input":{ ...arguments matching the tool's input schema... }}
` + "```" + `
2. Otherwise, reply with plain text (your analysis, answer, or final report).

Rules: never combine a tool block with other text; use only a tool name that was provided to you; "input" must be a JSON object. You may emit up to 4 tool blocks in one turn, back to back with nothing between them, ONLY when the calls are independent (none needs another's result) — they run in parallel and each result comes back labelled; otherwise emit exactly one tool block. After your tool block(s), stop: never write what a tool will return. The available tools are listed under "# Available tools"; the conversation is supplied in the user messages.`

// claudeCLIProvider implements llm.Provider against the Claude Code CLI.
type claudeCLIProvider struct {
	cfg    Config
	binary string
	// relay, when set, forwards each CLI call to a remote claude-relay that holds
	// the subscription, instead of running a local `claude` binary. Used when this
	// host cannot reach Anthropic itself (e.g. a firewalled laptop). See
	// claude_relay.go; the binary field is then unused.
	relay *claudeRelayClient
}

// newClaudeCLIProvider resolves the CLI binary (or a remote relay) and returns the
// provider. An unresolvable binary is reported here so a misconfigured profile
// fails at construction (like a missing key) rather than on the first model call.
func newClaudeCLIProvider(cfg Config) (*claudeCLIProvider, error) {
	if cfg.Model == "" {
		cfg.Model = DefaultClaudeModel
	}
	// Relay mode: the `claude` binary lives on a remote host that holds the
	// subscription; this machine needs no local binary (and typically has none,
	// its network being the reason to relay). Every call is forwarded over HTTP.
	if rc := newClaudeRelayClientFromEnv(); rc != nil {
		return &claudeCLIProvider{cfg: cfg, relay: rc}, nil
	}
	bin, err := resolveClaudeBinary(cfg)
	if err != nil {
		return nil, err
	}
	return &claudeCLIProvider{cfg: cfg, binary: bin}, nil
}

// resolveClaudeBinary locates the `claude` executable: explicit CLIPath, then
// the CLAUDE_CLI_PATH env var, then PATH.
func resolveClaudeBinary(cfg Config) (string, error) {
	for _, cand := range []string{strings.TrimSpace(cfg.CLIPath), strings.TrimSpace(os.Getenv(claudeCLIEnvPath))} {
		if cand == "" {
			continue
		}
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand, nil
		}
		return "", fmt.Errorf("claude-cli: configured binary %q not found", cand)
	}
	name := "claude"
	if runtime.GOOS == "windows" {
		name = "claude.exe"
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("claude-cli: the 'claude' binary is not on PATH; set %s to its full path", claudeCLIEnvPath)
}

// Complete and Stream delegate to the shared subscription-CLI turn logic
// (subscription.go), which parses the tool protocol out of the reply and shapes
// it into a message / the normalized event sequence the harness expects.
func (p *claudeCLIProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return cliComplete(ctx, "claude-cli", p.invoke, req)
}

func (p *claudeCLIProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return cliStream(ctx, "claude-cli", p.invoke, req)
}

// invoke runs one model turn. When ARTEX attaches a session id to the context
// (every agent/worker run does), it continues a persistent Claude Code session
// and sends only the messages that are new since the last turn, so the earlier
// history is served from the prompt cache instead of being re-sent and
// re-written every turn (see claudesession.go). Without a session id it falls
// back to a stateless, fully replayed call.
func (p *claudeCLIProvider) invoke(ctx context.Context, req llm.CompletionRequest) (string, llm.Usage, error) {
	if isSupportCall(ctx, req) {
		return p.invokeSupport(ctx, req)
	}
	if key := transcript.SessionIDFrom(ctx); key != "" {
		// Keyed by model too: a profile failover to another model must not
		// --resume a conversation whose cache belongs to a different model.
		return p.invokeSession(ctx, key+"|"+p.cfg.Model, req)
	}
	return p.invokeStateless(ctx, req)
}

// invokeStateless replays the whole request in a throwaway, unsaved session.
func (p *claudeCLIProvider) invokeStateless(ctx context.Context, req llm.CompletionRequest) (string, llm.Usage, error) {
	system, user := buildFreshTurn(req)
	text, usage, err := p.runCLI(ctx, p.agentRun(req), []string{"--no-session-persistence"}, "", system, user)
	logCall(ctx, "stateless", transcript.SessionIDFrom(ctx), len(system), len(user), usage)
	return text, usage, err
}

// cliRun holds the per-call model settings.
type cliRun struct {
	model  string   // --model
	effort string   // --effort; "" = the CLI default
	maxOut int      // output token cap (CLAUDE_CODE_MAX_OUTPUT_TOKENS)
	env    []string // extra KEY=VALUE environment entries
}

// minOutputCap keeps small request caps from starving a thinking model: the
// cap counts thinking too, and a 1K cap with adaptive thinking can leave no room
// for the answer.
const minOutputCap = 16000

// agentRun is the run for an agent turn: the profile's model and effort, with
// output bounded by the request's max_tokens (the CLI otherwise allows 64K,
// and degenerate repeating replies ran all the way to it).
func (p *claudeCLIProvider) agentRun(req llm.CompletionRequest) cliRun {
	return cliRun{model: p.cfg.Model, effort: strings.TrimSpace(p.cfg.ReasoningEffort), maxOut: max(req.MaxTokens, minOutputCap)}
}

// supportModelEnv picks the model for support calls (see isSupportCall).
// Unset = "sonnet"; "same" = the profile's own model.
const supportModelEnv = "ARTEX_SUPPORT_MODEL"

// isSupportCall reports whether a request is bookkeeping rather than agent
// reasoning: no tools, thinking explicitly disabled, and made inside an ARTEX
// session (the graph-digest compactor, the context-compaction summarizer, side-
// question summaries). The intercept approval judge also disables thinking but
// carries no session id, so it stays on the profile's model: it makes a scope
// decision.
func isSupportCall(ctx context.Context, req llm.CompletionRequest) bool {
	return len(req.Tools) == 0 && req.Thinking == "disabled" && transcript.SessionIDFrom(ctx) != ""
}

// invokeSupport serves a support call: one stateless request on a smaller model
// with thinking off, and with prompt caching off — its prompt is never reused,
// so caching it only pays the cache-write premium (measured: ~600 one-shot
// digest sessions a week, every one a cache miss).
func (p *claudeCLIProvider) invokeSupport(ctx context.Context, req llm.CompletionRequest) (string, llm.Usage, error) {
	run := cliRun{
		model:  p.cfg.Model,
		maxOut: max(req.MaxTokens, minOutputCap),
		env:    []string{"DISABLE_PROMPT_CACHING=1", "CLAUDE_CODE_DISABLE_THINKING=1", "MAX_THINKING_TOKENS=0"},
	}
	switch m := strings.TrimSpace(os.Getenv(supportModelEnv)); m {
	case "":
		run.model = "sonnet"
	case "same":
	default:
		run.model = m
	}
	system, user := buildFreshTurn(req)
	text, usage, err := p.runCLI(ctx, run, []string{"--no-session-persistence"}, "", system, user)
	logCall(ctx, "support", transcript.SessionIDFrom(ctx)+"|"+run.model, len(system), len(user), usage)
	if run.model == p.cfg.Model || ctx.Err() != nil || isUsageLimitErr(err) || (err == nil && !isCLIAPIError(text)) {
		return text, usage, err
	}
	// The smaller model refused or failed (seen live: its safeguards flagged a
	// plain host-probe prompt). Pentest digests and summaries are routine for the
	// profile's model, so retry once on it rather than lose the digest.
	log.Printf("[claude-cli] support call on %s failed (%v %q), retrying on %s", run.model, err, clipBody(text), p.cfg.Model)
	run.model = p.cfg.Model
	text2, usage2, err := p.runCLI(ctx, run, []string{"--no-session-persistence"}, "", system, user)
	usage.Add(usage2)
	logCall(ctx, "support", transcript.SessionIDFrom(ctx)+"|"+run.model, len(system), len(user), usage2)
	return text2, usage, err
}

// isCLIAPIError reports whether the CLI handed back its own API error notice
// as if it were the reply (e.g. "API Error: ... safeguards flagged this message").
func isCLIAPIError(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), "API Error:")
}

// baseArgs are the flags every call shares: print mode, stream-json in/out, and
// the isolation that makes the binary a bare model for ARTEX:
//
//	--tools ""                 Claude Code executes nothing.
//	--system-prompt-file       (added by runCLI) replaces Claude Code's own
//	                           system prompt; a file avoids the OS command-line
//	                           length limit, so ARTEX's shared instructions and
//	                           tool catalogue can live there and be cached.
//	--strict-mcp-config        with no --mcp-config => zero MCP servers.
//	--setting-sources ""       loads no user/project/local settings or CLAUDE.md.
//	(no --exclude-dynamic-system-prompt-sections: see the note in the list)
func baseArgs(run cliRun) []string {
	args := []string{
		"-p",
		"--model", run.model,
		"--tools", "",
		"--verbose",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--strict-mcp-config",
		"--setting-sources", "",
		// NOT --exclude-dynamic-system-prompt-sections: it does not drop Claude
		// Code's per-machine env sections (cwd, shell, git status), it MOVES them
		// into the first user message, and unlike --system-prompt the file variant
		// does not disable it. That re-introduced Claude Code's environment into
		// ARTEX's agent (caught by TestClaudeCLINoBleed). The custom system
		// prompt file already replaces those sections.
	}
	// Map ARTEX's effort knob onto the CLI's. Thinking is switched off only for
	// support calls (through the environment, see invokeSupport).
	if run.effort != "" {
		args = append(args, "--effort", run.effort)
	}
	return args
}

// runCLI runs the binary once with baseArgs plus extra (session flags), using
// system as the system prompt (via a file) and sending prompt as a single
// stream-json user message. dir is the working directory; "" means a throwaway
// empty directory. A session's directory must be stable, because Claude Code
// stores (and resumes) sessions per working directory.
func (p *claudeCLIProvider) runCLI(ctx context.Context, run cliRun, extra []string, dir, system, prompt string) (string, llm.Usage, error) {
	// Run the binary (locally, or on the remote relay that holds the subscription)
	// and get its raw stream-json stdout, stderr, and process error. The parse
	// path below is identical for both.
	var (
		stdout    []byte
		stderrStr string
		runErr    error
	)
	if p.relay != nil {
		stdout, stderrStr, runErr = p.relay.exec(ctx, run, extra, dir, system, prompt)
	} else {
		stdout, stderrStr, runErr = p.execLocal(ctx, run, extra, dir, system, prompt)
	}
	// Parse stdout even when the CLI exited non-zero: a subscription that hit its
	// usage limit reports it as stream-json frames (a rejected rate_limit_event /
	// an is_error result) and may exit non-zero, and that signal must not be lost
	// behind a generic "run failed".
	text, usage, perr := parseCLIStream(stdout)
	if perr != nil && isUsageLimitErr(perr) {
		return "", usage, perr
	}
	if runErr != nil {
		msg := strings.TrimSpace(stderrStr)
		if msg == "" {
			msg = runErr.Error()
		}
		if looksLikeUsageLimit(msg) {
			return "", usage, usageLimitError("claude-cli", 0, msg)
		}
		// Keep whatever usage the CLI reported: a failed call can still have
		// consumed tokens, and dropping them hides that spend from the ledger.
		return "", usage, fmt.Errorf("claude-cli: run failed: %s", clipBody(msg))
	}
	return text, usage, perr
}

// execLocal runs the `claude` binary once (baseArgs + the extra session flags),
// with system written to a file in dir and prompt sent as one stream-json user
// message. dir=="" means a throwaway working directory, created and removed here;
// a session's dir must be stable because Claude Code stores (and resumes) sessions
// per working directory. It returns the raw stdout/stderr and the process error
// for runCLI to parse. The relay server (claude_relay.go) calls this too.
func (p *claudeCLIProvider) execLocal(ctx context.Context, run cliRun, extra []string, dir, system, prompt string) ([]byte, string, error) {
	// An empty, ARTEX-owned working directory means Claude Code's walk-up
	// discovery of a project CLAUDE.md or .mcp.json finds nothing.
	if dir == "" {
		d, err := os.MkdirTemp("", "artex-cli-")
		if err != nil {
			return nil, "", fmt.Errorf("claude-cli: temp dir: %w", err)
		}
		dir = d
		defer os.RemoveAll(d)
	}
	sysFile := filepath.Join(dir, "artex-system.md")
	if err := os.WriteFile(sysFile, []byte(system), 0o600); err != nil {
		return nil, "", fmt.Errorf("claude-cli: write system prompt: %w", err)
	}
	args := append(baseArgs(run), "--system-prompt-file", sysFile)
	cmd := exec.CommandContext(ctx, p.binary, append(args, extra...)...)
	// Force the subscription (OAuth) path: a stray ANTHROPIC_API_KEY in ARTEX's
	// environment would otherwise make Claude Code bill that key instead of the
	// subscription. Everything else in the environment is preserved so the CLI
	// still finds its OAuth credentials.
	cmd.Env = envWithout(os.Environ(), "ANTHROPIC_API_KEY", "CLAUDE_CODE_MAX_OUTPUT_TOKENS",
		"DISABLE_PROMPT_CACHING", "CLAUDE_CODE_DISABLE_THINKING", "MAX_THINKING_TOKENS")
	if run.maxOut > 0 {
		cmd.Env = append(cmd.Env, "CLAUDE_CODE_MAX_OUTPUT_TOKENS="+strconv.Itoa(run.maxOut))
	}
	cmd.Env = append(cmd.Env, run.env...)
	cmd.Dir = dir

	line, err := json.Marshal(map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": prompt},
	})
	if err != nil {
		return nil, "", fmt.Errorf("claude-cli: encode input: %w", err)
	}
	cmd.Stdin = bytes.NewReader(append(line, '\n'))

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	return stdout.Bytes(), stderr.String(), runErr
}

// parseCLIStream reads the CLI's stream-json output: it concatenates the text of
// every assistant content block and reads token usage from the terminal result
// frame. An is_error result is surfaced as an error.
func parseCLIStream(out []byte) (string, llm.Usage, error) {
	var text strings.Builder
	var usage llm.Usage
	var resultText string
	var sawResult bool
	// limitRejected/limitResets come from a rate_limit_event whose status is
	// "rejected": the subscription's usage window is used up.
	var limitRejected bool
	var limitResets int64

	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024) // event frames can be large
	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		var ev struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
			IsError bool   `json:"is_error"`
			Result  string `json:"result"`
			Message struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
			Usage         *cliUsage      `json:"usage"`
			RateLimitInfo *rateLimitInfo `json:"rate_limit_info"`
		}
		if json.Unmarshal(raw, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "rate_limit_event":
			if ri := ev.RateLimitInfo; ri != nil {
				ri.debugLog()
				if strings.EqualFold(ri.Status, "rejected") {
					limitRejected, limitResets = true, ri.ResetsAt
				}
			}
		case "assistant":
			for _, b := range ev.Message.Content {
				if b.Type == "text" {
					text.WriteString(b.Text)
				}
			}
		case "result":
			sawResult = true
			resultText = ev.Result
			if ev.Usage != nil {
				usage = ev.Usage.toUsage()
			}
			if ev.IsError {
				body := resultText
				if body == "" {
					body = "the CLI reported an error result"
				}
				if limitRejected || looksLikeUsageLimit(body) {
					return "", usage, usageLimitError("claude-cli", limitResets, body)
				}
				return "", usage, fmt.Errorf("claude-cli: %s", clipBody(body))
			}
		}
	}
	assembled := text.String()
	// A rejected usage window with no real reply means the call was refused for
	// quota, even if the CLI did not also flag an error result.
	if limitRejected && strings.TrimSpace(assembled) == "" {
		return "", usage, usageLimitError("claude-cli", limitResets, resultText)
	}
	// Fall back to the result frame's summary text if no assistant text blocks
	// were captured (some CLI paths only populate "result").
	if strings.TrimSpace(assembled) == "" && sawResult {
		assembled = resultText
	}
	// Strip any Claude Code turn scaffolding the model echoed into the reply, so
	// it never reaches a plain-text consumer (summaries/reports) or the tool-call
	// parser. Done here, the single point all CLI output passes through.
	assembled = stripCLIScaffolding(assembled)
	if strings.TrimSpace(assembled) == "" {
		return "", usage, fmt.Errorf("claude-cli: the subscription backend returned no content")
	}
	return assembled, usage, nil
}

// cliUsage mirrors the token fields on the CLI's result frame.
type cliUsage struct {
	InputTokens         int `json:"input_tokens"`
	OutputTokens        int `json:"output_tokens"`
	CacheReadTokens     int `json:"cache_read_input_tokens"`
	CacheCreationTokens int `json:"cache_creation_input_tokens"`
}

// toUsage maps the CLI's usage onto norma's convention, where InputTokens is the
// WHOLE prompt (uncached + cache read + cache written; see norma's Anthropic
// provider). The CLI reports only the uncached remainder (~2 tokens a call once
// caching works), and passing that through made the harness believe every
// context was tiny: compaction never triggered, budgets and dashboards
// undercounted.
func (u cliUsage) toUsage() llm.Usage {
	return llm.Usage{
		InputTokens:      u.InputTokens + u.CacheReadTokens + u.CacheCreationTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens,
		CacheWriteTokens: u.CacheCreationTokens,
	}
}

// splitSystem separates ARTEX's system prompt into the static part (cacheable,
// fixed for a run) and the dynamic part after DynamicBoundary (e.g. the
// deferred-tools block, which can change mid-run).
func splitSystem(req llm.CompletionRequest) (static, dynamic string) {
	segs := req.System
	cut := len(segs)
	if req.DynamicBoundary > 0 && req.DynamicBoundary < len(segs) {
		cut = req.DynamicBoundary
	}
	return strings.TrimSpace(strings.Join(segs[:cut], "\n\n")), strings.TrimSpace(strings.Join(segs[cut:], "\n\n"))
}

// writeToolCatalog renders the offered tools with their input schemas.
func writeToolCatalog(b *strings.Builder, tools []llm.ToolSchema) {
	b.WriteString("Call one of these with the tool protocol described in the system prompt.\n\n")
	for _, t := range tools {
		schema, _ := json.Marshal(t.InputSchema)
		fmt.Fprintf(b, "## %s\n%s\ninput schema: %s\n\n", t.Name, strings.TrimSpace(t.Description), string(schema))
	}
}

// toolNames maps tool_use ids to tool names, so a tool result can be labelled
// with the tool it answers (the model never sees ARTEX's synthetic ids).
func toolNames(msgs []llm.Message) map[string]string {
	names := map[string]string{}
	for _, m := range msgs {
		for _, blk := range m.Content {
			if blk.Type == llm.BlockToolUse && blk.ID != "" {
				names[blk.ID] = blk.Name
			}
		}
	}
	return names
}

// buildUserTurn flattens the whole request into one prompt. Ordered for prompt
// caching: content that is stable across turns first (static system prompt,
// tool catalogue, the append-only transcript), and content that can change last
// (dynamic system segments, the turn instruction), so successive prompts share
// the longest possible prefix.
func buildUserTurn(req llm.CompletionRequest) string {
	static, dynamic := splitSystem(req)
	var b strings.Builder
	if static != "" {
		b.WriteString("# System instructions\n\n")
		b.WriteString(static)
		b.WriteString("\n\n")
	}
	if len(req.Tools) > 0 {
		b.WriteString("# Available tools\n\n")
		writeToolCatalog(&b, req.Tools)
	}
	b.WriteString("# Conversation so far\n\n")
	names := toolNames(req.Messages)
	for _, m := range req.Messages {
		writeTranscriptMessage(&b, m, names)
	}
	if dynamic != "" {
		b.WriteString("# Current context (part of the system instructions)\n\n")
		b.WriteString(dynamic)
		b.WriteString("\n\n")
	}
	b.WriteString("# Your turn\n\n")
	b.WriteString("Produce only your next assistant turn, following the tool protocol.")
	return b.String()
}

// writeTranscriptMessage renders one message's blocks in a readable, role-tagged
// form the model can follow. names maps tool_use ids to tool names (may be nil).
func writeTranscriptMessage(b *strings.Builder, m llm.Message, names map[string]string) {
	fmt.Fprintf(b, "## %s\n", strings.ToUpper(string(m.Role)))
	for _, blk := range m.Content {
		switch blk.Type {
		case llm.BlockText:
			if s := strings.TrimSpace(blk.Text); s != "" {
				b.WriteString(s)
				b.WriteString("\n")
			}
		case llm.BlockThinking:
			// Omit reasoning from the replay: it is not needed to continue and
			// cannot be validly replayed through this path.
		case llm.BlockToolUse:
			writeToolCallFence(b, blk.Name, blk.Input)
		case llm.BlockToolResult:
			var inner strings.Builder
			for _, c := range blk.Content {
				if c.Type == llm.BlockText {
					inner.WriteString(c.Text)
				}
			}
			tag := "tool result"
			if blk.IsError {
				tag = "tool result (error)"
			}
			who := blk.ToolUseID
			if n := names[blk.ToolUseID]; n != "" {
				who = n
			}
			fmt.Fprintf(b, "[%s from %s]\n%s\n", tag, who, strings.TrimSpace(inner.String()))
		}
	}
	b.WriteString("\n")
}

// writeToolCallFence renders a prior assistant tool call using the EXACT protocol
// the model is told to emit — a ```tool fence — never a separate
// "[tool call -> ...]" notation. A distinct replay notation taught the model a
// second tool-call format the parser does not accept; the model then imitated it
// for its live calls, which came back as unparseable text, and (seeing no tool
// result arrive) it fabricated the results, confabulating the whole loop. One
// consistent format in both the history and the instructions removes that.
func writeToolCallFence(b *strings.Builder, name string, input json.RawMessage) {
	in := strings.TrimSpace(string(input))
	if in == "" || !json.Valid([]byte(in)) {
		in = "{}"
	}
	b.WriteString("```tool\n{\"name\":")
	b.WriteString(strconv.Quote(name))
	b.WriteString(",\"input\":")
	b.WriteString(in)
	b.WriteString("}\n```\n")
}

// fabricationMarkers mark where a reply stops being the model's own turn and
// starts replaying the conversation scaffolding: a hallucinated user turn, a
// fabricated tool result, or one of our own section headers echoed back. The
// model is sometimes induced to CONTINUE the transcript it was handed — it writes
// its turn and then role-plays the USER side (a "## USER" header, an invented
// "<<<UNTRUSTED_OUTPUT ...>>>" result) and keeps going. The nonce-wrapped
// untrusted-output marker and the bracketed labels are ARTEX's own framing that a
// genuine assistant turn never emits, so they are safe cut points.
var fabricationMarkers = []string{
	"\n## USER",
	"\n## ASSISTANT",
	"\n# New messages since your last turn",
	"\n# Your turn",
	"\n# Conversation so far",
	"<<<UNTRUSTED_OUTPUT",
	"\n[tool result from ",
}

// truncateFabrication cuts a reply at the first point the model began replaying
// the other side of the conversation. The model's genuine turn is everything
// before that; the rest is confabulated and must never be stored or executed (it
// can contain a fabricated tool result, or a fabricated finding call built on
// invented evidence).
func truncateFabrication(reply string) string {
	for _, mk := range []string{"## USER", "## ASSISTANT", "# New messages since your last turn", "# Conversation so far"} {
		if strings.HasPrefix(reply, mk) {
			return ""
		}
	}
	cut := len(reply)
	for _, mk := range fabricationMarkers {
		if i := strings.Index(reply, mk); i >= 0 && i < cut {
			cut = i
		}
	}
	return reply[:cut]
}

// Claude Code injects its own per-turn scaffolding into the model's context — a
// `<total_tokens>N tokens left</total_tokens>` budget tag, bare role labels
// (system/user/assistant), and `[Note]` lines — and because ARTEX drives the CLI
// as a bare model, the model sometimes echoes that scaffolding into its reply
// (observed leading a worker turn: "system<total_tokens>15000000 tokens
// left</total_tokens>\n\nuser" before a genuine Bash call). None of it is ever
// legitimate model output. It is STRIPPED, not truncated like fabricationMarkers:
// the leak leads the reply and a real tool call follows it in the same turn, so
// cutting at the tag would discard the call. The budget tag is the anchor; an
// adjacent bare role word is removed only when it sits on its own (same line
// before the tag, or alone on the line after it) so prose like "user accounts"
// is never clipped. A word boundary keeps "filesystem" from matching "system".
var (
	cliBudgetScaffold = regexp.MustCompile(`(?is)(?:\b(?:system|user|assistant|human)\b[ \t]*)?<total_tokens>.*?</total_tokens>(?:[ \t\r\n]*\b(?:system|user|assistant|human)\b[ \t]*(?:\r?\n|\z))?`)
	cliNoteLine       = regexp.MustCompile(`(?m)^[ \t]*\[Note\][ \t]*\r?\n?`)
)

// stripCLIScaffolding removes Claude Code's echoed turn scaffolding from a reply.
// It is a cheap no-op unless a telltale token is present, and is idempotent, so
// it is safe to apply on both the plain-text and the tool-calling parse paths.
func stripCLIScaffolding(s string) string {
	if !strings.Contains(s, "<total_tokens>") && !strings.Contains(s, "[Note]") {
		return s
	}
	s = cliBudgetScaffold.ReplaceAllString(s, "")
	s = cliNoteLine.ReplaceAllString(s, "")
	return s
}

// bracketToolCall recovers a tool call the model wrote in the
// "[tool call -> <name> input=<json>]" replay notation instead of a ```tool
// fence, so a stray call executes rather than vanishing as text. It reconstructs
// a {"name","input"} object and reuses buildToolCall (honoring the call
// regardless of the offered set, like an explicit fence). The returned span
// covers the whole bracketed form so it can be stripped from the visible text.
func bracketToolCall(reply string) (start, end int, block *llm.ContentBlock) {
	const lead = "[tool call -> "
	i := strings.Index(reply, lead)
	if i < 0 {
		return -1, -1, nil
	}
	after := i + len(lead)
	sep := strings.Index(reply[after:], " input=")
	if sep < 0 {
		return -1, -1, nil
	}
	name := strings.TrimSpace(reply[after : after+sep])
	if name == "" {
		return -1, -1, nil
	}
	bpos := after + sep + len(" input=")
	brace := strings.IndexByte(reply[bpos:], '{')
	if brace < 0 {
		return -1, -1, nil
	}
	objStart := bpos + brace
	e := balancedEnd(reply, objStart)
	if e < 0 {
		return -1, -1, nil
	}
	obj := `{"name":` + strconv.Quote(name) + `,"input":` + reply[objStart:e] + `}`
	tc := buildToolCall(obj, nil)
	if tc == nil {
		return -1, -1, nil
	}
	end = e
	if trimmed := strings.TrimLeft(reply[e:], " \t"); strings.HasPrefix(trimmed, "]") {
		end = e + (len(reply[e:]) - len(trimmed)) + 1
	}
	return i, end, tc
}

// parseCLIReply splits the model's reply into visible text and an optional tool
// call. The model is asked to emit a {"name","input"} object (ideally fenced),
// but in practice it varies the wrapping — prose before the object, a bare object,
// a ```json / ```tool / plain ``` / no fence at all. So rather than match one
// shape, we scan for the first balanced JSON object anywhere in the reply that
// names a known tool (findToolCall), which covers every wrapping. The known-tool
// guard keeps an illustrative JSON snippet in prose from being mistaken for a call.
func parseCLIReply(reply string, tools []llm.ToolSchema) (visible string, tool *llm.ContentBlock) {
	// 0) Remove any Claude Code turn scaffolding the model echoed (a
	//    "<total_tokens>…</total_tokens>" budget tag / bare role labels / "[Note]"),
	//    then drop any hallucinated continuation of the transcript (a fabricated
	//    USER turn / tool result the model wrote after its own turn) BEFORE parsing,
	//    so neither leaks into the visible text nor into an ingested tool call.
	reply = stripCLIScaffolding(reply)
	if cut := truncateFabrication(reply); len(cut) < len(reply) {
		// Tracked so the rate of invented post-tool-call text stays visible
		// (measured ~9% of calls before; each one wastes its output tokens).
		log.Printf("[claude-cli] dropped %d chars of invented text after the reply (kept %d)", len(reply)-len(cut), len(cut))
		reply = cut
	}
	known := make(map[string]bool, len(tools))
	for _, t := range tools {
		known[t.Name] = true
	}
	// 1) An explicit ```tool / ```json fence is an unambiguous intent marker: honor
	//    the call even if its name is not in the offered set (known=nil, no guard).
	//    If the name is wrong or the tool is not bound to this agent, the harness
	//    returns an "unknown tool" result the model can self-correct from — far
	//    better than the call silently vanishing as text (the original bug: the
	//    pentest chat agent is not given "Bash", so a fenced Bash call was dropped).
	if s, e, tc := fencedToolCall(reply); tc != nil {
		return cleanAround(reply, s, e), tc
	}
	// 2) The model may emit its call in the "[tool call -> Name input={...}]" replay
	//    notation (imitated from an older history format) instead of a fence;
	//    recover it rather than let it leak as text and strand the worker.
	if s, e, tc := bracketToolCall(reply); tc != nil {
		return cleanAround(reply, s, e), tc
	}
	// 3) No fence: scan for a balanced JSON object that names a KNOWN tool. The
	//    known-tool guard here prevents an illustrative JSON snippet in prose from
	//    being mistaken for a call.
	if s, e, tc := findToolCall(reply, known); tc != nil {
		return cleanAround(reply, s, e), tc
	}
	// 4) Last resort: an unfenced call whose final brace the model dropped (no
	//    opening fence, so the fenced-path repair never saw it). Repair ≤4 missing
	//    closers and honor it if it names a known tool, rather than leak it as text
	//    and silently end the worker run on a one-brace slip.
	if s, e, tc := repairedToolCall(reply, known); tc != nil {
		return cleanAround(reply, s, e), tc
	}
	return strings.TrimSpace(reply), nil
}

// maxCallsPerTurn caps the independent tool calls accepted from one reply. The
// harness runs them in parallel; each saved turn is one less re-read of the
// whole context.
const maxCallsPerTurn = 4

// parseCLIReplyCalls is parseCLIReply allowing several calls in one turn. Only one
// strict shape counts as several calls: 2..maxCallsPerTurn well-formed ```tool
// blocks back to back, with nothing but whitespace between them — what a model
// writes for independent parallel calls. Anything else (prose between blocks,
// which can be planning around an imagined result; a block that needs repair)
// goes through the single-call parser unchanged.
func parseCLIReplyCalls(reply string, tools []llm.ToolSchema) (visible string, calls []llm.ContentBlock) {
	clean := truncateFabrication(stripCLIScaffolding(reply))
	if s, e, multi := adjacentFencedCalls(clean); len(multi) >= 2 {
		return cleanAround(clean, s, e), multi
	}
	visible, tc := parseCLIReply(reply, tools)
	if tc != nil {
		calls = []llm.ContentBlock{*tc}
	}
	return visible, calls
}

// adjacentFencedCalls parses consecutive strict ```tool blocks starting at the
// first one; it returns their span and calls (fewer than two = not a multi-call).
func adjacentFencedCalls(reply string) (start, end int, calls []llm.ContentBlock) {
	const marker = "```tool"
	start = strings.Index(reply, marker)
	if start < 0 {
		return -1, -1, nil
	}
	pos, end := start, start
	for len(calls) < maxCallsPerTurn && strings.HasPrefix(reply[pos:], marker) {
		b := strings.IndexByte(reply[pos:], '{')
		if b < 0 || strings.TrimSpace(reply[pos+len(marker):pos+b]) != "" {
			break
		}
		e := balancedEnd(reply, pos+b)
		if e < 0 {
			break
		}
		tc := buildToolCall(reply[pos+b:e], nil)
		after := strings.TrimLeft(reply[e:], " \t\r\n")
		if tc == nil || !strings.HasPrefix(after, "```") || strings.HasPrefix(after, marker) {
			break
		}
		calls = append(calls, *tc)
		end = e + (len(reply[e:]) - len(after)) + 3
		next := strings.TrimLeft(reply[end:], " \t\r\n")
		pos = end + (len(reply[end:]) - len(next))
	}
	return start, end, calls
}

// cleanAround returns the reply with the byte span [s,e) removed and any stray
// code-fence markers stripped from what remains.
func cleanAround(reply string, s, e int) string {
	visible := reply[:s] + reply[e:]
	for _, f := range []string{"```tool", "```json", "```"} {
		visible = strings.ReplaceAll(visible, f, "")
	}
	return strings.TrimSpace(visible)
}

// fencedToolCall finds a ```tool / ```json fenced JSON object and parses it as a
// call WITHOUT the known-tool guard. The returned span covers the fence markers
// and the object so they can be stripped from the visible text.
func fencedToolCall(reply string) (start, end int, block *llm.ContentBlock) {
	mpos := -1
	for _, m := range []string{"```tool", "```json"} {
		if i := strings.Index(reply, m); i >= 0 && (mpos < 0 || i < mpos) {
			mpos = i
		}
	}
	if mpos < 0 {
		return -1, -1, nil
	}
	brace := strings.IndexByte(reply[mpos:], '{')
	if brace < 0 {
		return -1, -1, nil
	}
	bpos := mpos + brace
	var tc *llm.ContentBlock
	e := balancedEnd(reply, bpos)
	if e > 0 {
		tc = buildToolCall(reply[bpos:e], nil) // nil known => honor regardless of name
	}
	if tc == nil {
		// Brace matching can be thrown off by quotes the model forgot to escape
		// (an odd count flips the in-string state). Inside a fence the object
		// is simply everything from its first '{' to the last '}' before the
		// closing fence, independent of quoting.
		if closing := strings.LastIndex(reply, "```"); closing > bpos {
			if last := strings.LastIndexByte(reply[:closing], '}'); last > bpos {
				if tc = buildToolCall(reply[bpos:last+1], nil); tc != nil {
					e = last + 1
				}
			}
		}
	}
	if tc == nil {
		return -1, -1, nil
	}
	// swallow an optional closing ``` fence so it is not left in the visible text
	if rest := strings.TrimLeft(reply[e:], " \t\r\n"); strings.HasPrefix(rest, "```") {
		e += (len(reply[e:]) - len(rest)) + 3
	}
	return mpos, e, tc
}

// buildToolCall parses one JSON object as a {"name","input"} tool call. When known
// is non-nil, the name must be in it (guards against JSON snippets in prose); a nil
// known applies no name guard. Unknown top-level fields are ignored; a missing or
// invalid input becomes "{}".
func buildToolCall(jsonText string, known map[string]bool) *llm.ContentBlock {
	var call struct {
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	// Models often write multi-line commands (PowerShell here-strings, heredocs,
	// scripts) with RAW newlines/tabs inside the JSON string instead of \n / \t
	// escapes. Strict JSON rejects that, which used to drop a complete, valid
	// tool call as plain text. Escape raw control characters inside string
	// literals first; this is lossless (the decoded command keeps its line
	// breaks) and a no-op for already-valid JSON.
	raw := strings.TrimSpace(jsonText)
	ok := json.Unmarshal([]byte(escapeRawControlInStrings(raw)), &call) == nil
	if !ok {
		// Fallback for quotes the model forgot to escape inside a string
		// (typically source code pasted into a command, e.g. Foo("Init")).
		// Only reached when the JSON is invalid anyway.
		repaired := repairJSONStrings(raw)
		ok = json.Unmarshal([]byte(repaired), &call) == nil
		// Explicitly fenced calls only (known == nil): the model sometimes
		// drops the final closing brace(s). Append them when every string is
		// closed; a call cut off INSIDE a string is never completed (that
		// would run a truncated command).
		if !ok && known == nil {
			if closed, can := closeUnbalanced(repaired); can {
				ok = json.Unmarshal([]byte(closed), &call) == nil
			}
		}
	}
	if !ok {
		return nil
	}
	if call.Name == "" {
		return nil
	}
	if known != nil && !known[call.Name] {
		return nil
	}
	input := strings.TrimSpace(string(call.Input))
	if input == "" || !json.Valid([]byte(input)) {
		input = "{}"
	}
	return &llm.ContentBlock{Type: llm.BlockToolUse, ID: newToolCallID(), Name: call.Name, Input: json.RawMessage(input)}
}

// escapeRawControlInStrings rewrites raw control characters (< 0x20) that appear
// inside JSON string literals as their JSON escapes (\n, \r, \t, \u00XX). Text
// outside strings, and already-escaped sequences, are left untouched.
func escapeRawControlInStrings(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 16)
	inStr, esc := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inStr {
			if c == '"' {
				inStr = true
			}
			b.WriteByte(c)
			continue
		}
		switch {
		case esc:
			esc = false
			b.WriteByte(c)
		case c == '\\':
			esc = true
			b.WriteByte(c)
		case c == '"':
			inStr = false
			b.WriteByte(c)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20:
			fmt.Fprintf(&b, `\u%04x`, c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// repairJSONStrings is a fallback repair for model-written JSON whose string
// values contain unescaped double quotes (and raw control characters). Inside a
// string, a '"' is taken as the closing quote only if what follows is legal
// after a JSON string (see closesString); otherwise it is content and escaped.
func repairJSONStrings(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 64)
	inStr, esc := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inStr {
			if c == '"' {
				inStr = true
			}
			b.WriteByte(c)
			continue
		}
		switch {
		case esc:
			esc = false
			b.WriteByte(c)
		case c == '\\':
			esc = true
			b.WriteByte(c)
		case c == '"':
			if closesString(s, i+1) {
				inStr = false
				b.WriteByte(c)
			} else {
				b.WriteString(`\"`)
			}
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20:
			fmt.Fprintf(&b, `\u%04x`, c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// closeUnbalanced appends the closing '}' / ']' a JSON text is missing at its
// end. It refuses (false) when the text ends inside a string (truncated
// content), when brackets are mismatched, or when more than 4 closers would be
// needed (not a simple dropped-brace slip).
func closeUnbalanced(s string) (string, bool) {
	var stack []byte
	inStr, esc := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			stack = append(stack, '}')
		case '[':
			stack = append(stack, ']')
		case '}', ']':
			if len(stack) == 0 || stack[len(stack)-1] != c {
				return "", false
			}
			stack = stack[:len(stack)-1]
		}
	}
	if inStr || len(stack) == 0 || len(stack) > 4 {
		return "", false
	}
	var b strings.Builder
	b.WriteString(strings.TrimRight(s, " \t\r\n"))
	for i := len(stack) - 1; i >= 0; i-- {
		b.WriteByte(stack[i])
	}
	return b.String(), true
}

func skipJSONSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	return i
}

// closesString reports whether s[j:] (just after a quote) is what may legally
// follow a JSON string. It looks ahead through a chain of `, "token"` items to
// the next structural character, so JSON (`"a", "b"]}` / `,"key":`) is told
// apart from source code that merely contains quotes (`Foo("a")`,
// `vec!["a", "b"];`, `assert!(x, "msg")`).
func closesString(s string, j int) bool {
	for steps := 0; steps < 64; steps++ {
		k := skipJSONSpace(s, j)
		if k >= len(s) {
			return true
		}
		switch c := s[k]; c {
		case ':':
			return true // it was an object key
		case '}', ']':
			// A JSON container closes into ',' '}' ']' or the end; code
			// typically continues with ';' ')' etc.
			after := skipJSONSpace(s, k+1)
			return after >= len(s) || strings.IndexByte(",}]", s[after]) >= 0
		case ',':
			k = skipJSONSpace(s, k+1)
			if k >= len(s) {
				return false
			}
			switch n := s[k]; {
			case n == '"':
				end := strings.IndexByte(s[k+1:], '"')
				if end < 0 {
					return false
				}
				j = k + 1 + end + 1 // continue after that quoted token
				continue
			case n == '{' || n == '[' || n == '-' || (n >= '0' && n <= '9'):
				return true
			default:
				return strings.HasPrefix(s[k:], "true") || strings.HasPrefix(s[k:], "false") || strings.HasPrefix(s[k:], "null")
			}
		default:
			return false
		}
	}
	return false
}

// balancedEnd returns the index just past the '}' that closes the object opening
// at s[start] ('{'), or -1 if it never closes. String-aware so that braces or
// quotes inside JSON string literals don't throw off the depth count.
func balancedEnd(s string, start int) int {
	depth := 0
	inStr := false
	esc := false
	for j := start; j < len(s); j++ {
		c := s[j]
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return j + 1
			}
		}
	}
	return -1
}

// findToolCall returns the byte span [start,end) and parsed block of the first
// balanced JSON object in text that buildToolCall accepts as a known-tool call.
func findToolCall(text string, known map[string]bool) (start, end int, block *llm.ContentBlock) {
	for i := 0; i < len(text); i++ {
		if text[i] != '{' {
			continue
		}
		e := balancedEnd(text, i)
		if e < 0 {
			continue
		}
		if tc := buildToolCall(text[i:e], known); tc != nil {
			return i, e, tc
		}
		i = e - 1 // skip past this complete object before scanning further
	}
	return -1, -1, nil
}

// repairedToolCall recovers an UNFENCED tool-call object whose trailing brace(s)
// the model dropped, so a one-brace slip does not strand the worker as plain text
// (observed on task 4/i1033: a bare `{"name":"Bash","input":{…"timeout_ms":30000}`
// — missing the outer `}` — followed by a stray closing ``` and no opening fence,
// so neither fencedToolCall nor findToolCall caught it). It is the last resort,
// after the fenced/bracket/balanced paths: for each `{` that does NOT already
// balance and whose first key is "name", it strips a stray trailing fence, lets
// closeUnbalanced append the ≤4 missing closers, and honors the result only if it
// names a KNOWN tool (closeUnbalanced refuses truncated-mid-string content, and
// the known-tool guard keeps unbalanced prose JSON from being treated as a call).
func repairedToolCall(text string, known map[string]bool) (start, end int, block *llm.ContentBlock) {
	for i := 0; i < len(text); i++ {
		if text[i] != '{' {
			continue
		}
		if balancedEnd(text, i) >= 0 {
			continue // already balanced: findToolCall handled (or rejected) it
		}
		if j := skipJSONSpace(text, i+1); !strings.HasPrefix(text[j:], `"name"`) {
			continue // only a call-shaped object ({"name":…}) is eligible
		}
		repaired, ok := closeUnbalanced(stripTrailingFence(text[i:]))
		if !ok {
			continue
		}
		if tc := buildToolCall(repaired, known); tc != nil {
			// Consume to the end of the reply: the dropped-brace object (and any
			// stray trailing fence) runs to the end, so nothing real follows it.
			return i, len(text), tc
		}
	}
	return -1, -1, nil
}

// stripTrailingFence removes a stray closing code fence (and trailing whitespace)
// that a model sometimes emits after an unfenced JSON object, so closeUnbalanced
// appends the missing brace to the object itself rather than after the backticks.
func stripTrailingFence(s string) string {
	s = strings.TrimRight(s, " \t\r\n")
	for _, f := range []string{"```tool", "```json", "```"} {
		if strings.HasSuffix(s, f) {
			return strings.TrimRight(s[:len(s)-len(f)], " \t\r\n")
		}
	}
	return s
}

// newToolCallID returns a synthetic tool_use id (the CLI protocol has none).
func newToolCallID() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "cli_toolcall"
	}
	return "cli_" + fmt.Sprintf("%x", buf[:])
}

// envWithout returns env with every "KEY=..." entry for key removed.
func envWithout(env []string, keys ...string) []string {
	out := env[:0:0]
next:
	for _, e := range env {
		for _, k := range keys {
			if strings.HasPrefix(e, k+"=") {
				continue next
			}
		}
		out = append(out, e)
	}
	return out
}
