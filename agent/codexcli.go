// ChatGPT-subscription backend ("codex-cli").
//
// The OpenAI counterpart of claude-cli: it drives the operator's ChatGPT plan
// through OpenAI's official Codex CLI (`codex exec`), which authenticates with
// the ChatGPT login saved by `codex login` instead of a metered API key. Same
// design as claude-cli: ARTEX stays the agent; Codex is used purely as a model.
//
// Isolation (mirrors claude-cli's hardening, flags per OpenAI's codex docs):
//   - features.shell_tool=false, web_search=disabled, features.view_image=false,
//     features.multi_agent=false: Codex executes nothing itself; ARTEX runs tools.
//   - model_instructions_file=<file>: REPLACES Codex's built-in coding-agent
//     instructions with our bare-model preamble + tool protocol, so Codex's own
//     persona does not bleed into ARTEX's agent (the bug we hit with claude-cli).
//   - --ignore-user-config (no user config.toml / MCP servers), --ignore-rules,
//     project_doc_max_bytes=0 and a throwaway working dir (-C) so no AGENTS.md
//     or project context is picked up; --ephemeral so no session files persist;
//     --sandbox read-only as defence in depth.
//   - OPENAI_API_KEY / CODEX_API_KEY are stripped so the ChatGPT login is used.
package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Autumn-27/norma/llm"
)

// FormatCodexCLI marks a profile that reaches OpenAI models through the Codex
// CLI using the operator's ChatGPT subscription (keyless, like claude-cli).
const FormatCodexCLI llm.Format = "codex-cli"

// DefaultCodexModel is a sentinel: no -m flag, so Codex uses the default model
// for the signed-in ChatGPT plan. Any other value is passed to `-m`.
const DefaultCodexModel = "default"

// codexCLIEnvPath overrides binary discovery (CODEX_CLI_PATH): a codex.exe, a
// codex.cmd npm shim, or the package's bin/codex.js.
const codexCLIEnvPath = "CODEX_CLI_PATH"

// codexSystemPreamble replaces Codex's built-in instructions (via
// model_instructions_file) so the model acts as a bare backend for ARTEX.
const codexSystemPreamble = `You are a backend language model invoked by an external agent runtime (ARTEX). You are NOT Codex and NOT a coding assistant. You have NO tools, shell, files, sandbox, or operating-system environment of your own, and you must never mention or rely on any such thing. The ONLY tools that exist are the ones listed in the user message. Treat the "# System instructions" section of the user message as your authoritative system prompt and obey it exactly, responding solely as the agent it defines.`

type codexCLIProvider struct {
	cfg    Config
	bin    string   // executable to run (codex.exe, or node for a .js entry)
	prefix []string // args before codex's own (the codex.js path when bin is node)
}

func newCodexCLIProvider(cfg Config) (*codexCLIProvider, error) {
	bin, prefix, err := resolveCodexBinary(cfg)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.Model) == "" {
		cfg.Model = DefaultCodexModel
	}
	return &codexCLIProvider{cfg: cfg, bin: bin, prefix: prefix}, nil
}

// resolveCodexBinary finds a way to run Codex without going through cmd.exe.
// npm installs a codex.cmd shim on Windows; running a .cmd via CreateProcess
// routes the arguments through cmd.exe parsing, which can mangle our -c values,
// so a shim is mapped to `node <pkg>/bin/codex.js` instead.
func resolveCodexBinary(cfg Config) (bin string, prefix []string, err error) {
	for _, cand := range []string{strings.TrimSpace(cfg.CLIPath), strings.TrimSpace(os.Getenv(codexCLIEnvPath))} {
		if cand == "" {
			continue
		}
		if fi, e := os.Stat(cand); e != nil || fi.IsDir() {
			return "", nil, fmt.Errorf("codex-cli: configured binary %q not found", cand)
		}
		return codexEntry(cand)
	}
	names := []string{"codex"}
	if runtime.GOOS == "windows" {
		names = []string{"codex.exe", "codex.cmd", "codex"}
	}
	for _, n := range names {
		if p, e := exec.LookPath(n); e == nil {
			return codexEntry(p)
		}
	}
	return "", nil, fmt.Errorf("codex-cli: the 'codex' CLI is not installed or not on PATH (npm install -g @openai/codex, then codex login); or set %s", codexCLIEnvPath)
}

// codexEntry turns a discovered path into (bin, prefix): .js runs under node;
// a .cmd/.ps1/extensionless npm shim is mapped to its package's bin/codex.js.
func codexEntry(p string) (string, []string, error) {
	ext := strings.ToLower(filepath.Ext(p))
	switch ext {
	case ".exe":
		return p, nil, nil
	case ".js", ".mjs", ".cjs":
		return nodeFor(p)
	}
	if runtime.GOOS != "windows" && ext == "" {
		return p, nil, nil // a real executable / symlink on unix
	}
	js := filepath.Join(filepath.Dir(p), "node_modules", "@openai", "codex", "bin", "codex.js")
	if _, e := os.Stat(js); e == nil {
		return nodeFor(js)
	}
	return "", nil, fmt.Errorf("codex-cli: found %q but could not locate @openai/codex/bin/codex.js next to it; set %s to codex.exe or codex.js", p, codexCLIEnvPath)
}

func nodeFor(js string) (string, []string, error) {
	node, err := exec.LookPath("node")
	if err != nil {
		return "", nil, fmt.Errorf("codex-cli: node is required to run %s: %v", js, err)
	}
	return node, []string{js}, nil
}

func (p *codexCLIProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return cliComplete(ctx, "codex-cli", p.invoke, req)
}

func (p *codexCLIProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return cliStream(ctx, "codex-cli", p.invoke, req)
}

// codexArgs builds the `codex exec` argument list. instrPath is the
// model_instructions_file; dir is the throwaway working directory.
func codexArgs(cfg Config, dir, instrPath string) []string {
	args := []string{
		"exec",
		"--json",
		"--ephemeral",
		"--skip-git-repo-check",
		"--sandbox", "read-only",
		"--ignore-user-config",
		"--ignore-rules",
		"-C", dir,
		// -c values are unquoted on purpose: Codex parses them as TOML when it
		// can and otherwise as a literal string, and quotes are a liability on
		// Windows argument passing. Forward slashes keep the path literal-safe.
		"-c", "features.shell_tool=false",
		"-c", "web_search=disabled",
		"-c", "features.view_image=false",
		"-c", "features.multi_agent=false",
		"-c", "project_doc_max_bytes=0",
		"-c", "model_instructions_file=" + filepath.ToSlash(instrPath),
	}
	if m := strings.TrimSpace(cfg.Model); m != "" && m != DefaultCodexModel {
		args = append(args, "-m", m)
	}
	if eff := strings.TrimSpace(cfg.ReasoningEffort); eff != "" {
		args = append(args, "-c", "model_reasoning_effort="+eff)
	}
	return append(args, "-") // prompt from stdin
}

func (p *codexCLIProvider) invoke(ctx context.Context, req llm.CompletionRequest) (string, llm.Usage, error) {
	dir, err := os.MkdirTemp("", "artex-codex-")
	if err != nil {
		return "", llm.Usage{}, fmt.Errorf("codex-cli: temp dir: %w", err)
	}
	defer os.RemoveAll(dir)
	instr := filepath.Join(dir, "instructions.md")
	if err := os.WriteFile(instr, []byte(codexSystemPreamble+"\n\n"+claudeToolProtocol), 0o600); err != nil {
		return "", llm.Usage{}, fmt.Errorf("codex-cli: write instructions: %w", err)
	}

	cmd := exec.CommandContext(ctx, p.bin, append(append([]string{}, p.prefix...), codexArgs(p.cfg, dir, instr)...)...)
	cmd.Dir = dir
	// Force the ChatGPT-login path: an API key in the environment would make
	// Codex bill that key instead of the subscription.
	cmd.Env = envWithout(envWithout(os.Environ(), "OPENAI_API_KEY"), "CODEX_API_KEY")
	cmd.Stdin = strings.NewReader(buildUserTurn(req))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	runErr := cmd.Run()
	text, usage, perr := parseCodexStream(stdout.Bytes())
	if perr != nil && isUsageLimitErr(perr) {
		return "", usage, perr
	}
	if runErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = runErr.Error()
		}
		if looksLikeUsageLimit(msg) {
			return "", usage, usageLimitError("codex-cli", 0, msg)
		}
		if perr != nil {
			return "", usage, perr // the structured event error is more precise
		}
		return "", llm.Usage{}, fmt.Errorf("codex-cli: run failed: %s", clipBody(msg))
	}
	return text, usage, perr
}

// parseCodexStream reads `codex exec --json` JSONL: agent_message items carry
// the reply text, turn.completed carries token usage, turn.failed / error carry
// failures. Error event shapes are not documented, so both {"message":...} and
// {"error":{"message":...}} are accepted. A usage-limit message anywhere becomes
// a UsageLimitError so the pool rotates to another vendor.
func parseCodexStream(out []byte) (string, llm.Usage, error) {
	var texts []string
	var usage llm.Usage
	var failed, lastErr string

	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		var ev struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Item    *struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
			Usage *struct {
				InputTokens       int `json:"input_tokens"`
				CachedInputTokens int `json:"cached_input_tokens"`
				OutputTokens      int `json:"output_tokens"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &ev) != nil {
			continue
		}
		msg := ev.Message
		if msg == "" && ev.Error != nil {
			msg = ev.Error.Message
		}
		switch ev.Type {
		case "item.completed":
			if ev.Item != nil && ev.Item.Type == "agent_message" && strings.TrimSpace(ev.Item.Text) != "" {
				texts = append(texts, ev.Item.Text)
			}
		case "turn.completed":
			if u := ev.Usage; u != nil {
				cached := u.CachedInputTokens
				if cached > u.InputTokens {
					cached = u.InputTokens
				}
				// OpenAI counts cached tokens inside input_tokens; ARTEX's Usage
				// keeps them apart (Anthropic convention).
				usage = llm.Usage{InputTokens: u.InputTokens - cached, CacheReadTokens: cached, OutputTokens: u.OutputTokens}
			}
		case "turn.failed":
			if msg == "" {
				msg = string(raw)
			}
			failed = msg
		case "error":
			if msg != "" {
				lastErr = msg
			}
		}
	}
	for _, m := range []string{failed, lastErr} {
		if m != "" && looksLikeUsageLimit(m) {
			return "", usage, usageLimitError("codex-cli", 0, m)
		}
	}
	if failed != "" {
		return "", usage, fmt.Errorf("codex-cli: turn failed: %s", clipBody(failed))
	}
	text := strings.Join(texts, "\n")
	if strings.TrimSpace(text) == "" {
		// "error" events can be transient (e.g. a reconnect that later
		// succeeded); they only matter when the turn produced nothing.
		if lastErr != "" {
			return "", usage, fmt.Errorf("codex-cli: %s", clipBody(lastErr))
		}
		return "", usage, fmt.Errorf("codex-cli: the subscription backend returned no content")
	}
	return text, usage, nil
}
