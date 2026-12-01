package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

func TestExtendsSession(t *testing.T) {
	u1 := llm.UserText("go")
	a1 := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("calling")}}
	tr := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("cli_1", "200 OK", false)}}
	prev := messageFPs([]llm.Message{u1})

	cur := []llm.Message{u1, a1, tr}
	if start, _, ok := extendsSession(prev, cur, messageFPs(cur)); !ok || start != 2 {
		t.Fatalf("append-only continuation: start=%d ok=%v", start, ok)
	}
	// history rewritten (compaction replaced the first message)
	rew := []llm.Message{llm.UserText("summary of earlier work"), a1, tr}
	if _, _, ok := extendsSession(prev, rew, messageFPs(rew)); ok {
		t.Fatal("rewritten history must not extend")
	}
	// same messages re-sent (retry): nothing new
	if _, _, ok := extendsSession(prev, []llm.Message{u1}, prev); ok {
		t.Fatal("identical request must not extend")
	}
	// next message after the prefix is not our assistant reply
	odd := []llm.Message{u1, tr, tr}
	if _, _, ok := extendsSession(prev, odd, messageFPs(odd)); ok {
		t.Fatal("must require our assistant reply at the boundary")
	}
}

// A chat resumed on a later day carries a new date in the run reminder (message
// 0). That must not discard the cached conversation; any other rewrite must.
func TestExtendsSessionToleratesNewDate(t *testing.T) {
	day1 := llm.UserText(runReminderPrefix + "\nToday's date is 2026-11-24.\n</system-reminder>")
	day2 := llm.UserText(runReminderPrefix + "\nToday's date is 2026-11-25.\n</system-reminder>")
	u1 := llm.UserText("go")
	a1 := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("ok")}}
	u2 := llm.UserText("next")
	prev := messageFPs([]llm.Message{day1, u1})

	cur := []llm.Message{day2, u1, a1, u2}
	start, changed, ok := extendsSession(prev, cur, messageFPs(cur))
	if !ok || !changed || start != 3 {
		t.Fatalf("new date must extend with reminderChanged: start=%d changed=%v ok=%v", start, changed, ok)
	}
	d := buildDeltaTurn(llm.CompletionRequest{Messages: cur}, start, "", "", deltaChanges{reminder: day2.Content[0].Text})
	if !strings.Contains(d, "2026-11-25") || !strings.Contains(d, "next") {
		t.Fatalf("delta must carry the new date and the new message:\n%s", d)
	}
	// A changed first message that is not the run reminder is a real rewrite.
	other := []llm.Message{llm.UserText("something else"), u1, a1, u2}
	if _, _, ok := extendsSession(prev, other, messageFPs(other)); ok {
		t.Fatal("a non-reminder first message change must not extend")
	}
}

// When tools are only taken away (Bash hidden for the wrap-up), the resumed
// session gets a one-line notice, not the whole catalogue again.
func TestWriteToolsUpdate(t *testing.T) {
	bash := llm.ToolSchema{Name: "Bash", Description: "BASH-DESCRIPTION"}
	rf := llm.ToolSchema{Name: "record_fact", Description: "RECORD-FACT-DESCRIPTION"}

	var b strings.Builder
	writeToolsUpdate(&b, []string{"Bash", "record_fact"}, []llm.ToolSchema{rf})
	if s := b.String(); !strings.Contains(s, "no longer available: Bash") || strings.Contains(s, "RECORD-FACT-DESCRIPTION") {
		t.Fatalf("removal-only update should be a short notice:\n%s", s)
	}
	b.Reset()
	writeToolsUpdate(&b, []string{"record_fact"}, []llm.ToolSchema{rf, bash})
	if s := b.String(); !strings.Contains(s, "Updated tool list") || !strings.Contains(s, "BASH-DESCRIPTION") {
		t.Fatalf("an added tool needs the full catalogue:\n%s", s)
	}
}

// Session state written by one backend process is restored by the next, and
// idle sessions are dropped (with their directory) instead of restored.
func TestClaudeSessionPersistence(t *testing.T) {
	root := t.TempDir()
	t.Setenv(claudeSessionsDirEnv, root)

	live := &claudeSession{key: "exp1-worker-i7|m", uuid: "u-live", dir: filepath.Join(root, "live"),
		staticFP: "sfp", toolsFP: "tfp", toolNames: []string{"Bash"}, msgFPs: []string{"a", "b"}, lastUsed: time.Now()}
	stale := &claudeSession{key: "exp1-worker-i8|m", uuid: "u-stale", dir: filepath.Join(root, "stale"),
		msgFPs: []string{"a"}, lastUsed: time.Now().Add(-2 * claudeSessionIdle)}
	for _, s := range []*claudeSession{live, stale} {
		if err := os.MkdirAll(s.dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.dir, sessionSystemFile), []byte("SYSTEM-"+s.uuid), 0o600); err != nil {
			t.Fatal(err)
		}
		s.save()
	}

	claudeSessions.Lock()
	saved := claudeSessions.m
	claudeSessions.m = map[string]*claudeSession{}
	loadClaudeSessions()
	got, gotStale := claudeSessions.m[live.key], claudeSessions.m[stale.key]
	claudeSessions.m = saved
	claudeSessions.Unlock()

	if got == nil || got.uuid != "u-live" || got.system != "SYSTEM-u-live" || len(got.msgFPs) != 2 || got.toolNames[0] != "Bash" {
		t.Fatalf("live session not restored intact: %+v", got)
	}
	if gotStale != nil {
		t.Fatal("idle session must not be restored")
	}
	if _, err := os.Stat(stale.dir); !os.IsNotExist(err) {
		t.Fatal("idle session's directory must be removed")
	}
	// reset() forgets the saved state too.
	got.reset()
	if _, err := os.Stat(filepath.Join(live.dir, sessionStateFile)); !os.IsNotExist(err) {
		t.Fatal("reset must delete the saved state")
	}
}

func TestSessionOnlyTail(t *testing.T) {
	if sessionOnlyTail(context.Background()) != 0 {
		t.Fatal("no tail by default")
	}
	if sessionOnlyTail(withSessionOnlyTail(context.Background(), 2)) != 2 {
		t.Fatal("tail not carried")
	}
}

func TestBuildDeltaTurn(t *testing.T) {
	req := llm.CompletionRequest{
		System: []string{"STATIC-PROMPT", "DYNAMIC-PART"}, DynamicBoundary: 1,
		Tools: []llm.ToolSchema{{Name: "Bash"}},
		Messages: []llm.Message{
			llm.UserText("OLD-USER"),
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "cli_9", Name: "Bash", Input: []byte(`{}`)}}},
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("cli_9", "NEW-RESULT", false)}},
		},
	}
	static, dynamic := splitSystem(req)
	if static != "STATIC-PROMPT" || dynamic != "DYNAMIC-PART" {
		t.Fatalf("split: %q / %q", static, dynamic)
	}
	d := buildDeltaTurn(req, 2, static, dynamic, deltaChanges{})
	if strings.Contains(d, "OLD-USER") || strings.Contains(d, "STATIC-PROMPT") || strings.Contains(d, "Available tools") {
		t.Fatalf("delta re-sent already-seen content:\n%s", d)
	}
	if !strings.Contains(d, "NEW-RESULT") {
		t.Fatalf("delta missing new tool result content:\n%s", d)
	}
	// The delta must NOT carry a continuable transcript scaffold: the "## USER"
	// role header, the "# New messages" / "# Your turn" document frame, or the
	// "[tool result from ...]" label are precisely what induced the model to
	// continue the transcript (fabricating the next tool result).
	for _, banned := range []string{"## USER", "## ASSISTANT", "# New messages", "# Your turn", "tool result from", "Produce only your next"} {
		if strings.Contains(d, banned) {
			t.Fatalf("delta carries continuable scaffold %q:\n%s", banned, d)
		}
	}
	d = buildDeltaTurn(req, 2, static, dynamic, deltaChanges{static: true, dynamic: true, tools: true})
	for _, want := range []string{"Updated system instructions", "STATIC-PROMPT", "Updated tool list", "DYNAMIC-PART"} {
		if !strings.Contains(d, want) {
			t.Errorf("changed-system delta missing %q", want)
		}
	}
}

// Full user turn keeps stable content first and the dynamic part last, so
// successive prompts share the longest prefix (OpenAI caches on prefixes).
func TestBuildUserTurnOrder(t *testing.T) {
	req := llm.CompletionRequest{System: []string{"STATIC", "DYN"}, DynamicBoundary: 1, Messages: []llm.Message{llm.UserText("HELLO")}}
	s := buildUserTurn(req)
	if !(strings.Index(s, "STATIC") < strings.Index(s, "HELLO") && strings.Index(s, "HELLO") < strings.Index(s, "DYN")) {
		t.Fatalf("order wrong:\n%s", s)
	}
}

// Live: two turns on one ARTEX session id. Turn 2 must resume (remember turn 1)
// and read the earlier prompt from the cache. Gated on CLAUDE_CLI_PATH.
func TestClaudeCLISessionCacheLive(t *testing.T) {
	bin := os.Getenv("CLAUDE_CLI_PATH")
	if bin == "" {
		t.Skip("set CLAUDE_CLI_PATH to run the live claude-cli session test")
	}
	cfg := ConfigFrom("claude-cli", "claude-opus-4-8", "", "", "")
	cfg.CLIPath = bin
	prov, err := cfg.NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	ctx = transcript.WithSessionID(ctx, "cachetest-"+newUUID())

	// A realistically large static system prompt (ARTEX's are ~20K+ tokens).
	big := strings.Repeat("You are a careful security assistant. Follow the rules of engagement precisely and report only verified facts. ", 450)
	sys := []string{big}
	u1 := llm.UserText("Remember this code word for later: ZEBRA-41. Reply with just OK.")
	m1, _, us1, err := prov.Complete(ctx, llm.CompletionRequest{System: sys, Messages: []llm.Message{u1}})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	t.Logf("turn 1 usage: %+v", us1)

	msgs := []llm.Message{u1, m1, llm.UserText("What was the code word? Reply with only the code word.")}
	m2, _, us2, err := prov.Complete(ctx, llm.CompletionRequest{System: sys, Messages: msgs})
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	t.Logf("turn 2 usage: %+v  reply=%q", us2, m2.Text())
	if !strings.Contains(strings.ToUpper(m2.Text()), "ZEBRA-41") {
		t.Errorf("resumed session lost history: %q", m2.Text())
	}
	if us2.CacheReadTokens == 0 {
		t.Errorf("turn 2 read nothing from the prompt cache: %+v", us2)
	}
}
