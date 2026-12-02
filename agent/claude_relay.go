// Remote relay for the claude-cli subscription backend.
//
// Problem this solves: the claude-cli provider drives the operator's Claude
// subscription by running the `claude` binary locally (claudecli.go). That only
// works where the machine can reach Anthropic. On a network that blocks Anthropic
// (a corporate firewall, an air-gapped-ish lab) the binary cannot authenticate at
// all — not even `claude setup-token`.
//
// Fix: run a small relay on a machine that DOES hold the subscription and can
// reach Anthropic, and point the firewalled ARTEX at it. Set
// ARTEX_CLAUDE_RELAY_URL (+ ARTEX_CLAUDE_RELAY_TOKEN) on the ARTEX side and the
// provider forwards each CLI call to the relay over HTTP instead of exec'ing a
// local binary. The relay runs the real `claude` for it and streams the result
// back. All the session/prompt-cache bookkeeping stays on the ARTEX side
// (claudesession.go) — only the single exec is relayed — and the subscription's
// OAuth token never leaves the relay host.
//
// Security model: the relay reconstructs the CLI arguments itself from a small
// typed request, so a caller can supply only the model, effort, output cap, the
// session-control flags, the system prompt and the turn text — never arbitrary
// flags. The binary therefore stays the same bare, tool-less model endpoint the
// local provider runs (no --tools, no --add-dir, no --mcp-config). Every request
// must carry a bearer token; bind the relay to localhost and expose it only
// through a tunnel (ngrok/cloudflared/SSH). The token is the sole gate, and a
// token holder spends the operator's subscription, so it must be long and secret.
package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// claudeRelayURLEnv points the claude-cli provider at a remote relay instead
	// of a local `claude` binary (e.g. https://abc123.ngrok-free.app). Set =>
	// relay mode. claudeRelayTokenEnv is the matching bearer token.
	claudeRelayURLEnv   = "ARTEX_CLAUDE_RELAY_URL"
	claudeRelayTokenEnv = "ARTEX_CLAUDE_RELAY_TOKEN"

	// claudeRelayCallTimeout caps one relayed model call end to end. The request's
	// own context deadline (shorter in practice) still applies; this is a backstop
	// so a hung relay cannot block a worker forever.
	claudeRelayCallTimeout = 20 * time.Minute

	// maxRelayBody bounds a relay request and response. Transcripts and stream-json
	// output are large but not this large.
	maxRelayBody = 64 << 20 // 64 MiB
)

// relayRequest is one forwarded CLI call. The caller supplies only model inputs;
// the relay builds the actual argv from them (see sanitizeRelayExtra / baseArgs).
type relayRequest struct {
	Model  string            `json:"model"`
	Effort string            `json:"effort,omitempty"`
	MaxOut int               `json:"max_out,omitempty"`
	Extra  []string          `json:"extra,omitempty"`   // session flags only; validated server-side
	Env    map[string]string `json:"env,omitempty"`     // whitelisted keys only
	DirKey string            `json:"dir_key,omitempty"` // stable session key (empty = throwaway dir)
	System string            `json:"system"`
	Prompt string            `json:"prompt"`
}

// relayResponse carries the raw stream-json stdout the relay's `claude` produced,
// its stderr, and any process error text, so the caller's parse path behaves
// exactly as it would for a local run.
type relayResponse struct {
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr,omitempty"`
	Error  string `json:"error,omitempty"`
}

// ---------------------------------------------------------------- client ---

type claudeRelayClient struct {
	url   string
	token string
	http  *http.Client
}

// newClaudeRelayClientFromEnv returns a relay client if ARTEX_CLAUDE_RELAY_URL is
// set, else nil (local-binary mode).
func newClaudeRelayClientFromEnv() *claudeRelayClient {
	url := strings.TrimRight(strings.TrimSpace(os.Getenv(claudeRelayURLEnv)), "/")
	if url == "" {
		return nil
	}
	token := strings.TrimSpace(os.Getenv(claudeRelayTokenEnv))
	if token == "" {
		log.Printf("[claude-cli] WARNING: %s is set but %s is empty; the relay will reject the call",
			claudeRelayURLEnv, claudeRelayTokenEnv)
	}
	log.Printf("[claude-cli] relay mode: forwarding CLI calls to %s", url)
	return &claudeRelayClient{
		url:   url,
		token: token,
		http:  &http.Client{Timeout: claudeRelayCallTimeout},
	}
}

// exec forwards one CLI call to the relay and returns the raw stdout/stderr and
// process error, mirroring claudeCLIProvider.execLocal's return shape.
func (c *claudeRelayClient) exec(ctx context.Context, run cliRun, extra []string, dir, system, prompt string) ([]byte, string, error) {
	body, err := json.Marshal(relayRequest{
		Model:  run.model,
		Effort: run.effort,
		MaxOut: run.maxOut,
		Extra:  extra,
		Env:    envSliceToMap(run.env),
		DirKey: dir,
		System: system,
		Prompt: prompt,
	})
	if err != nil {
		return nil, "", fmt.Errorf("claude-cli relay: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/cli", bytes.NewReader(body))
	if err != nil {
		return nil, "", fmt.Errorf("claude-cli relay: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("claude-cli relay: request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRelayBody))
	if err != nil {
		return nil, "", fmt.Errorf("claude-cli relay: read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("claude-cli relay: HTTP %d: %s", resp.StatusCode, clipBody(string(raw)))
	}
	var rr relayResponse
	if err := json.Unmarshal(raw, &rr); err != nil {
		return nil, "", fmt.Errorf("claude-cli relay: bad response: %w", err)
	}
	var runErr error
	if rr.Error != "" {
		runErr = errors.New(rr.Error)
	}
	return []byte(rr.Stdout), rr.Stderr, runErr
}

func envSliceToMap(env []string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	m := make(map[string]string, len(env))
	for _, e := range env {
		if i := strings.IndexByte(e, '='); i > 0 {
			m[e[:i]] = e[i+1:]
		}
	}
	return m
}

// ---------------------------------------------------------------- server ---

const claudeRelayWorkRootEnv = "CLAUDE_RELAY_WORKDIR"

// claudeRelayWorkRoot is where the relay keeps a stable working directory per
// session key, so Claude Code can resume the right session across calls. Point it
// at a persistent path so sessions survive a relay restart.
func claudeRelayWorkRoot() string {
	if d := strings.TrimSpace(os.Getenv(claudeRelayWorkRootEnv)); d != "" {
		return d
	}
	return filepath.Join(os.TempDir(), "artex-claude-relay")
}

// relaySessionID validates a Claude Code session id (the uuid newUUID produces),
// so only a well-formed id reaches --session-id / --resume.
var relaySessionID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// relayAllowedEnv is the only environment the caller may set: the support-call
// knobs the provider passes in cliRun.env (invokeSupport). Output cap and the
// subscription-forcing scrub are handled by execLocal from run.maxOut, not here.
var relayAllowedEnv = map[string]bool{
	"DISABLE_PROMPT_CACHING":       true,
	"CLAUDE_CODE_DISABLE_THINKING": true,
	"MAX_THINKING_TOKENS":          true,
}

// sanitizeRelayExtra permits only the session-control flags the provider adds as
// `extra` (claudesession.go / invokeStateless): --no-session-persistence,
// --session-id <uuid>, --resume <uuid>. Anything else is rejected, so a token
// holder cannot turn the relay's `claude` into anything but the bare model
// endpoint the provider uses (no --tools, --add-dir, --mcp-config, …).
func sanitizeRelayExtra(extra []string) ([]string, error) {
	out := make([]string, 0, len(extra))
	for i := 0; i < len(extra); i++ {
		switch extra[i] {
		case "--no-session-persistence":
			out = append(out, extra[i])
		case "--session-id", "--resume":
			if i+1 >= len(extra) {
				return nil, fmt.Errorf("claude-relay: %s needs a value", extra[i])
			}
			val := extra[i+1]
			if !relaySessionID.MatchString(val) {
				return nil, errors.New("claude-relay: invalid session id")
			}
			out = append(out, extra[i], val)
			i++
		default:
			return nil, fmt.Errorf("claude-relay: flag not allowed: %q", extra[i])
		}
	}
	return out, nil
}

func sanitizeRelayEnv(env map[string]string) ([]string, error) {
	if len(env) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		if !relayAllowedEnv[k] {
			return nil, fmt.Errorf("claude-relay: env not allowed: %q", k)
		}
		if len(v) > 16 {
			return nil, fmt.Errorf("claude-relay: env value too long: %q", k)
		}
		out = append(out, k+"="+v)
	}
	return out, nil
}

// ServeClaudeRelay runs the claude-cli relay on addr until ctx is cancelled. It
// resolves the local `claude` binary, then serves POST /cli (bearer-token gated)
// and GET /healthz. See the package comment for the security model. Used by
// cmd/claude-relay.
func ServeClaudeRelay(ctx context.Context, addr, token string) error {
	token = strings.TrimSpace(token)
	if token == "" {
		return errors.New("claude-relay: a bearer token is required (set CLAUDE_RELAY_TOKEN)")
	}
	bin, err := resolveClaudeBinary(Config{})
	if err != nil {
		return err
	}
	prov := &claudeCLIProvider{cfg: Config{}, binary: bin}
	root := claudeRelayWorkRoot()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("claude-relay: workdir %s: %w", root, err)
	}
	wantAuth := []byte("Bearer " + token)

	mux := http.NewServeMux()
	// Liveness: answer on /healthz, /healthz/ and the bare root, so a probe with a
	// trailing slash (browsers and many uptime checkers add one) still gets 200
	// instead of the exact-match 404 Go's router would otherwise return.
	health := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	}
	mux.HandleFunc("/healthz", health)
	mux.HandleFunc("/healthz/", health)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			health(w, r)
			return
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("/cli", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), wantAuth) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req relayRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRelayBody)).Decode(&req); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		extra, err := sanitizeRelayExtra(req.Extra)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		env, err := sanitizeRelayEnv(req.Env)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Map a session key to a stable working dir so --resume finds its session;
		// an empty key runs in a throwaway dir (execLocal makes and removes it).
		dir := ""
		if req.DirKey != "" {
			sum := sha256.Sum256([]byte(req.DirKey))
			dir = filepath.Join(root, hex.EncodeToString(sum[:8]))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				http.Error(w, "server error", http.StatusInternalServerError)
				return
			}
		}
		run := cliRun{
			model:  strings.TrimSpace(req.Model),
			effort: strings.TrimSpace(req.Effort),
			maxOut: req.MaxOut,
			env:    env,
		}
		if run.model == "" {
			run.model = DefaultClaudeModel
		}
		callCtx, cancel := context.WithTimeout(r.Context(), claudeRelayCallTimeout)
		defer cancel()
		stdout, stderr, runErr := prov.execLocal(callCtx, run, extra, dir, req.System, req.Prompt)
		resp := relayResponse{Stdout: string(stdout), Stderr: stderr}
		if runErr != nil {
			resp.Error = runErr.Error()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
		log.Printf("[claude-relay] model=%s session=%t out=%dB err=%v", run.model, req.DirKey != "", len(stdout), runErr)
	})

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No WriteTimeout: a model turn can legitimately take many minutes; the
		// per-call context deadline (claudeRelayCallTimeout) bounds a stuck call.
	}
	go func() {
		<-ctx.Done()
		sh, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sh)
	}()
	log.Printf("[claude-relay] listening on %s (claude=%s, workdir=%s)", addr, bin, root)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
