// Persistent Claude Code sessions for claude-cli, so the prompt cache works.
//
// Problem this fixes: replaying the whole ARTEX request as one fresh user
// message every turn meant each turn wrote its entire prompt (~20-80K tokens)
// to the prompt cache and never read any of it back. The prompt cache matches
// exact prefixes at content-block boundaries; one ever-changing block never
// matches, and the only stable piece (the short --system-prompt) is below the
// minimum cacheable size. Measured on this instance: 17.4M tokens written to the
// cache across 770 worker calls, 0 read.
//
// Fix: one Claude Code session per ARTEX session id and model. The first turn
// starts the session (--session-id <uuid>) with the full prompt; each later turn
// resumes it (--resume <uuid>) and sends only the messages ARTEX appended since
// our last reply (tool results, reminders, new user text). Claude Code holds the
// history as real messages with its own cache breakpoints, so the prior turns
// become cache reads.
//
// ARTEX history is append-only except when compaction rewrites it, so each turn
// checks that the request still extends what the session has seen:
//   - extends -> resume, send the delta (+ any changed system/tools).
//   - diverged, tool-less request with a different system prompt (the
//     compaction summarizer sharing the session id) -> one-off stateless call;
//     the session is left untouched.
//   - diverged otherwise (rewritten history, or the agent's own prompt changed)
//     -> start a fresh session that adopts the new prompt. Never keep replaying
//     the full transcript statelessly turn after turn.
//
// Session state is saved next to each session's working directory, so a backend
// restart resumes the live sessions instead of rewriting every one of them.
//
// Any failed call resets the session, so a retry never duplicates messages.
package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/llm"
)

// claudeSessionIdle evicts a session (and its working dir) unused this long.
const claudeSessionIdle = 6 * time.Hour

// claudeSessionsDirEnv overrides where session working dirs (and their saved
// state) live. Point it at a persistent volume so a container rebuild keeps the
// live sessions; the default is the OS temp dir.
const claudeSessionsDirEnv = "ARTEX_CLAUDE_SESSIONS_DIR"

// Files inside a session's working directory.
const (
	sessionStateFile  = "artex-session.json"
	sessionSystemFile = "artex-system.md" // written by runCLI on every call
)

func claudeSessionsRoot() string {
	if d := strings.TrimSpace(os.Getenv(claudeSessionsDirEnv)); d != "" {
		return d
	}
	return filepath.Join(os.TempDir(), "artex-claude-sessions")
}

type claudeSession struct {
	mu        sync.Mutex
	key       string   // ARTEX session id + model
	uuid      string   // Claude Code session id; "" = no live session
	dir       string   // stable working dir (Claude Code keys sessions by cwd)
	staticFP  string   // fingerprint of the static system prompt last sent
	dynamic   string   // dynamic system text last sent
	toolsFP   string   // fingerprint of the tool catalogue last sent
	toolNames []string // names in that catalogue, to describe a removal briefly
	system    string   // system prompt the conversation was started with
	msgFPs    []string // fingerprints of the ARTEX messages the session has seen
	lastUsed  time.Time
}

// savedSession is the on-disk form of a claudeSession. The system prompt is not
// duplicated here: runCLI already writes it to the same directory every call.
type savedSession struct {
	Key       string    `json:"key"`
	UUID      string    `json:"uuid"`
	StaticFP  string    `json:"static_fp"`
	Dynamic   string    `json:"dynamic"`
	ToolsFP   string    `json:"tools_fp"`
	ToolNames []string  `json:"tool_names"`
	MsgFPs    []string  `json:"msg_fps"`
	LastUsed  time.Time `json:"last_used"`
}

func (s *claudeSession) reset() {
	s.uuid, s.msgFPs, s.system = "", nil, ""
	_ = os.Remove(filepath.Join(s.dir, sessionStateFile))
}

// save persists the session so a restarted backend can resume it. Best effort:
// a failed save only costs a fresh session after a restart.
func (s *claudeSession) save() {
	b, err := json.Marshal(savedSession{
		Key: s.key, UUID: s.uuid, StaticFP: s.staticFP, Dynamic: s.dynamic,
		ToolsFP: s.toolsFP, ToolNames: s.toolNames, MsgFPs: s.msgFPs, LastUsed: s.lastUsed,
	})
	if err != nil {
		return
	}
	tmp := filepath.Join(s.dir, sessionStateFile+".tmp")
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, filepath.Join(s.dir, sessionStateFile))
	}
}

var claudeSessions = struct {
	sync.Mutex
	m    map[string]*claudeSession
	load sync.Once
}{m: map[string]*claudeSession{}}

// loadClaudeSessions restores the sessions a previous backend process saved,
// dropping (and deleting) the ones idle past claudeSessionIdle.
func loadClaudeSessions() {
	root := claudeSessionsRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	restored := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		raw, err := os.ReadFile(filepath.Join(dir, sessionStateFile))
		if err != nil {
			continue
		}
		var ss savedSession
		if json.Unmarshal(raw, &ss) != nil || ss.UUID == "" || ss.Key == "" {
			continue
		}
		if time.Since(ss.LastUsed) > claudeSessionIdle {
			_ = os.RemoveAll(dir)
			continue
		}
		system, err := os.ReadFile(filepath.Join(dir, sessionSystemFile))
		if err != nil {
			continue
		}
		claudeSessions.m[ss.Key] = &claudeSession{
			key: ss.Key, uuid: ss.UUID, dir: dir, staticFP: ss.StaticFP, dynamic: ss.Dynamic,
			toolsFP: ss.ToolsFP, toolNames: ss.ToolNames, system: string(system),
			msgFPs: ss.MsgFPs, lastUsed: ss.LastUsed,
		}
		restored++
	}
	if restored > 0 {
		log.Printf("[claude-cli] restored %d live session(s) from %s", restored, root)
	}
}

// getClaudeSession returns the session for a key, evicting idle ones on the way.
func getClaudeSession(key string) *claudeSession {
	claudeSessions.Lock()
	defer claudeSessions.Unlock()
	claudeSessions.load.Do(loadClaudeSessions)
	now := time.Now()
	for k, s := range claudeSessions.m {
		if k != key && now.Sub(s.lastUsed) > claudeSessionIdle && s.mu.TryLock() {
			delete(claudeSessions.m, k)
			os.RemoveAll(s.dir)
			s.mu.Unlock()
		}
	}
	s := claudeSessions.m[key]
	if s == nil {
		sum := sha256.Sum256([]byte(key))
		s = &claudeSession{key: key, dir: filepath.Join(claudeSessionsRoot(), hex.EncodeToString(sum[:8]))}
		claudeSessions.m[key] = s
	}
	s.lastUsed = now
	return s
}

func fingerprint(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:12])
}

func messageFPs(msgs []llm.Message) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = fingerprint(m)
	}
	return out
}

// runReminderPrefix starts the <system-reminder> norma's agentcore prepends as
// the first message of every request (today's date, fixed per run).
const runReminderPrefix = "<system-reminder>\n# currentDate"

func isRunReminder(m llm.Message) bool {
	return m.Role == llm.RoleUser && len(m.Content) == 1 &&
		m.Content[0].Type == llm.BlockText && strings.HasPrefix(m.Content[0].Text, runReminderPrefix)
}

// extendsSession reports whether cur continues the history the session holds:
// prev is a prefix of cur, followed by our own assistant reply and at least one
// new message. It returns the index where the new (unsent) messages start.
//
// The run reminder in cur[0] may differ from the one the session saw (a chat
// resumed on a later day carries a new date). That alone must not throw away the
// whole cached conversation, so it is tolerated and reported as reminderChanged;
// the caller sends the new reminder as part of the delta.
func extendsSession(prev []string, cur []llm.Message, curFPs []string) (start int, reminderChanged, ok bool) {
	n := len(prev)
	if n == 0 || len(cur) < n+2 {
		return 0, false, false
	}
	for i := 0; i < n; i++ {
		if prev[i] == curFPs[i] {
			continue
		}
		if i == 0 && isRunReminder(cur[0]) {
			reminderChanged = true
			continue
		}
		return 0, false, false
	}
	if cur[n].Role != llm.RoleAssistant { // must be the reply we produced
		return 0, false, false
	}
	return n + 1, reminderChanged, true
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

type sessionOnlyTailKey struct{}

// withSessionOnlyTail marks the last n messages of the next request as ones the
// caller will NOT keep in its own history (the malformed-tool-call re-ask: the
// bad reply and the nudge). The session still sends them, but records the
// history the caller will actually send next, so the following turn resumes
// instead of resetting.
func withSessionOnlyTail(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, sessionOnlyTailKey{}, n)
}

func sessionOnlyTail(ctx context.Context) int {
	n, _ := ctx.Value(sessionOnlyTailKey{}).(int)
	return n
}

func (p *claudeCLIProvider) invokeSession(ctx context.Context, key string, req llm.CompletionRequest) (string, llm.Usage, error) {
	s := getClaudeSession(key)
	s.mu.Lock()
	defer s.mu.Unlock()

	static, dynamic := splitSystem(req)
	staticFP, toolsFP := fingerprint(static), fingerprint(req.Tools)
	curFPs := messageFPs(req.Messages)
	commit := func(uuid, system string) {
		fps := curFPs
		if n := sessionOnlyTail(ctx); n > 0 && n < len(fps) {
			fps = fps[:len(fps)-n]
		}
		s.uuid, s.system, s.staticFP, s.dynamic, s.toolsFP, s.toolNames, s.msgFPs =
			uuid, system, staticFP, dynamic, toolsFP, toolSchemaNames(req.Tools), fps
		s.save()
	}

	if s.uuid != "" {
		start, reminderChanged, ok := extendsSession(s.msgFPs, req.Messages, curFPs)
		switch {
		case ok:
			ch := deltaChanges{
				static: staticFP != s.staticFP, dynamic: dynamic != s.dynamic,
				tools: toolsFP != s.toolsFP, prevTools: s.toolNames,
			}
			if reminderChanged {
				ch.reminder = req.Messages[0].Content[0].Text
			}
			prompt := buildDeltaTurn(req, start, static, dynamic, ch)
			// Same system text as the conversation started with (Claude Code
			// also replays its recorded snapshot on resume).
			text, usage, err := p.runCLI(ctx, p.agentRun(req), []string{"--resume", s.uuid}, s.dir, s.system, prompt)
			if err != nil && resumeRetryable(ctx, err) {
				// A transient failure: one more cheap resume before paying for a
				// fresh session that rewrites the whole prompt.
				log.Printf("[claude-cli] resume failed, retrying once: %v", err)
				var u2 llm.Usage
				text, u2, err = p.runCLI(ctx, p.agentRun(req), []string{"--resume", s.uuid}, s.dir, s.system, prompt)
				usage.Add(u2)
			}
			logCall(ctx, "resume", key, 0, len(prompt), usage)
			if err == nil {
				commit(s.uuid, s.system)
				return text, usage, nil
			}
			s.reset()
			if isUsageLimitErr(err) || ctx.Err() != nil {
				return "", usage, err // let the pool fail over / the caller stop
			}
			log.Printf("[claude-cli] session resume failed, starting a fresh session: %v", err)
		case len(req.Tools) == 0 && staticFP != s.staticFP:
			// A tool-less request with a different prompt sharing this session id
			// (the compaction summarizer): serve it one-off, keep the session.
			return p.invokeStateless(ctx, req)
		default:
			// Rewritten history (compaction) or the agent's own prompt changed:
			// start a new session that adopts it.
			s.reset()
		}
	}

	// Fresh session: full prompt, created under an id we choose so later turns
	// can resume it.
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return p.invokeStateless(ctx, req)
	}
	id := newUUID()
	system, user := buildFreshTurn(req)
	text, usage, err := p.runCLI(ctx, p.agentRun(req), []string{"--session-id", id}, s.dir, system, user)
	logCall(ctx, "fresh", key, len(system), len(user), usage)
	if err != nil {
		s.reset()
		return "", usage, err
	}
	commit(id, system)
	return text, usage, nil
}

// resumeRetryable reports whether a failed resume is worth one retry: not a
// spent subscription, not a cancelled call, and not a session Claude Code no
// longer has (which a retry cannot fix).
func resumeRetryable(ctx context.Context, err error) bool {
	if ctx.Err() != nil || isUsageLimitErr(err) {
		return false
	}
	return !strings.Contains(strings.ToLower(err.Error()), "no conversation found")
}

func toolSchemaNames(tools []llm.ToolSchema) []string {
	out := make([]string, len(tools))
	for i, t := range tools {
		out[i] = t.Name
	}
	return out
}

// deltaChanges says what changed since the session's last turn, besides the new
// messages themselves.
type deltaChanges struct {
	static, dynamic, tools bool
	prevTools              []string // tool names the session last saw
	reminder               string   // the run reminder, when it changed ("" = unchanged)
}

// buildDeltaTurn renders what the resumed session has not seen. The Claude Code
// session already holds the prior conversation as real messages, so the new turn
// is just the new user-side content (tool results, reminders) delivered PLAINLY —
// with no "# New messages" / "## USER" / "# Your turn" transcript scaffold. That
// scaffold made the user message look like a document to be continued, and the
// model continued it: it role-played the USER side, fabricating the next tool
// result and even a finding, instead of just taking its turn. Updated system
// instructions / tool list / dynamic context (all rare) are still sent, with a
// header, only when they change.
func buildDeltaTurn(req llm.CompletionRequest, start int, static, dynamic string, ch deltaChanges) string {
	var b strings.Builder
	if ch.reminder != "" {
		b.WriteString(strings.TrimSpace(ch.reminder))
		b.WriteString("\n\n")
	}
	if ch.static && static != "" {
		b.WriteString("# Updated system instructions\n\nThese replace the earlier system instructions.\n\n")
		b.WriteString(static)
		b.WriteString("\n\n")
	}
	if ch.tools {
		writeToolsUpdate(&b, ch.prevTools, req.Tools)
	}
	names := toolNames(req.Messages)
	for _, m := range req.Messages[start:] {
		writeDeltaMessage(&b, m, names)
	}
	if ch.dynamic && dynamic != "" {
		b.WriteString("# Current context (part of the system instructions)\n\n")
		b.WriteString(dynamic)
		b.WriteString("\n\n")
	}
	out := strings.TrimRight(b.String(), "\n")
	if strings.TrimSpace(out) == "" {
		// Degenerate delta (e.g. a message with no renderable text): keep the turn
		// non-empty so the resumed model still produces its next step.
		out = "(Continue with your next step.)"
	}
	return out
}

// writeToolsUpdate tells a resumed session its tools changed. When tools were
// only taken away (e.g. Bash hidden for the wrap-up phase) a one-line notice is
// enough; otherwise the complete new catalogue is sent.
func writeToolsUpdate(b *strings.Builder, prev []string, tools []llm.ToolSchema) {
	cur := make(map[string]bool, len(tools))
	for _, t := range tools {
		cur[t.Name] = true
	}
	had := make(map[string]bool, len(prev))
	var removed []string
	for _, n := range prev {
		had[n] = true
		if !cur[n] {
			removed = append(removed, n)
		}
	}
	onlyRemoved := len(prev) > 0 && len(removed) > 0
	for _, t := range tools {
		if !had[t.Name] {
			onlyRemoved = false
			break
		}
	}
	if onlyRemoved {
		fmt.Fprintf(b, "# Tool list update\n\nThese tools are no longer available: %s. Do not call them; every other tool is unchanged.\n\n",
			strings.Join(removed, ", "))
		return
	}
	b.WriteString("# Updated tool list\n\nThe available tools changed; this is the complete current list.\n\n")
	writeToolCatalog(b, tools)
}

// writeDeltaMessage renders one new user-side message as plain content: the text
// of a tool result (keeping ARTEX's own untrusted-output wrapper, which is the
// prompt-injection boundary) or a plain user message. No role header and no
// "[tool result from ...]" label — on a resumed session the model already knows
// it just called a tool, and any transcript-shaped framing here is exactly what
// induced the model to continue writing the transcript itself.
//
// When one turn ran several tools, each result gets a one-line label (its
// position and tool name) so the model can tell them apart; names maps tool-use
// ids to tool names.
func writeDeltaMessage(b *strings.Builder, m llm.Message, names map[string]string) {
	results := 0
	for _, blk := range m.Content {
		if blk.Type == llm.BlockToolResult {
			results++
		}
	}
	n := 0
	for _, blk := range m.Content {
		switch blk.Type {
		case llm.BlockText:
			if s := strings.TrimSpace(blk.Text); s != "" {
				b.WriteString(s)
				b.WriteString("\n\n")
			}
		case llm.BlockToolResult:
			n++
			var inner strings.Builder
			for _, c := range blk.Content {
				if c.Type == llm.BlockText {
					inner.WriteString(c.Text)
				}
			}
			s := strings.TrimSpace(inner.String())
			if results > 1 {
				label := fmt.Sprintf("[Result %d of %d: %s", n, results, names[blk.ToolUseID])
				if blk.IsError {
					label += ", error"
				}
				b.WriteString(label + "]\n")
				if s == "" {
					s = "(no output)"
				}
			}
			if s != "" {
				b.WriteString(s)
				b.WriteString("\n\n")
			}
		}
	}
}

// logCall records how one CLI call was served (fresh / resume / stateless), how
// big the prompt parts were and what it cost, both in the backend log and on the
// call's llm_usage row. A run of "stateless" lines for one session, or a "fresh"
// line mid-run, is a cache miss worth investigating.
func logCall(ctx context.Context, mode, key string, systemChars, userChars int, u llm.Usage) {
	llmrec.NoteCallMode(ctx, mode)
	log.Printf("[claude-cli] %s %s system=%d user=%d chars | in=%d read=%d write=%d out=%d",
		mode, key, systemChars, userChars, u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.OutputTokens)
}

// String helps debug logging.
func (s *claudeSession) String() string {
	return fmt.Sprintf("session %s (%d msgs)", s.uuid, len(s.msgFPs))
}
