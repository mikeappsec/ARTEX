package agent

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// TestParseCLIReply covers the wrappings the model actually uses around a tool
// call. The regression case is prose followed by an unfenced JSON object (and a
// bare-fence object): both used to leak as plain text with no tool executed.
func TestParseCLIReply(t *testing.T) {
	tools := []llm.ToolSchema{{Name: "Bash"}, {Name: "run_nuclei"}}
	bash := `{"name":"Bash","input":{"command":"curl -s https://x/","timeout_ms":300000}}`

	cases := []struct {
		name       string
		reply      string
		wantTool   string
		wantNoTool bool
		wantCmd    string // if set, assert input.command equals this
	}{
		{name: "bare object", reply: bash, wantTool: "Bash", wantCmd: "curl -s https://x/"},
		{name: "prose then unfenced json (the leak)", reply: "Let me probe those hosts:\n\n" + bash, wantTool: "Bash", wantCmd: "curl -s https://x/"},
		{name: "json fence", reply: "```json\n" + bash + "\n```", wantTool: "Bash"},
		{name: "tool fence", reply: "```tool\n" + bash + "\n```", wantTool: "Bash"},
		{name: "plain fence no lang", reply: "```\n" + bash + "\n```", wantTool: "Bash"},
		{name: "fence no newline", reply: "```json" + bash + "```", wantTool: "Bash"},
		{name: "nested braces in command", reply: `{"name":"Bash","input":{"command":"foreach($x in @(1)){ echo \"{$x}\" }"}}`, wantTool: "Bash"},
		{name: "plain text, no call", reply: "Here is the plan. I will start recon next.", wantNoTool: true},
		{name: "unfenced call to unknown tool is ignored", reply: `{"name":"DefinitelyNotATool","input":{}}`, wantNoTool: true},
		{name: "json example in prose is ignored", reply: "The schema looks like {\"foo\":1}. Proceeding.", wantNoTool: true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, tool := parseCLIReply(c.reply, tools)
			if c.wantNoTool {
				if tool != nil {
					t.Fatalf("expected no tool, got %q", tool.Name)
				}
				return
			}
			if tool == nil {
				t.Fatalf("expected tool %q, got none (leaked as text)", c.wantTool)
			}
			if tool.Name != c.wantTool {
				t.Fatalf("tool name = %q, want %q", tool.Name, c.wantTool)
			}
			if !json.Valid(tool.Input) {
				t.Fatalf("tool input is not valid JSON: %s", string(tool.Input))
			}
			if c.wantCmd != "" {
				var in struct {
					Command string `json:"command"`
				}
				if err := json.Unmarshal(tool.Input, &in); err != nil || in.Command != c.wantCmd {
					t.Fatalf("input.command = %q (err %v), want %q", in.Command, err, c.wantCmd)
				}
			}
		})
	}
}

// TestParseCLIReply_FencedHonorsUnofferedTool is the exact production bug: the
// pentest chat agent was NOT offered "Bash", so the known-tool guard silently
// dropped a valid fenced call and it leaked as text. An explicit ```tool fence
// must now be honored even when the tool is absent from the offered set, so the
// harness can surface an "unknown tool" result instead of the call vanishing.
func TestParseCLIReply_FencedHonorsUnofferedTool(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "report_finding"}, {Name: "list_assets"}} // no Bash
	reply := "I'll probe those hosts now.\n\n```tool\n{\"name\":\"Bash\",\"input\":{\"command\":\"curl -s https://x/\"}}\n```"
	_, tool := parseCLIReply(reply, offered)
	if tool == nil {
		t.Fatal("fenced Bash call leaked as text (guard dropped an unoffered tool)")
	}
	if tool.Name != "Bash" {
		t.Fatalf("tool name = %q, want Bash", tool.Name)
	}
}

// An UNFENCED call to a tool not in the offered set stays rejected, so prose JSON
// is never misread as a call.
func TestParseCLIReply_UnfencedUnofferedRejected(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "report_finding"}}
	_, tool := parseCLIReply(`Maybe run {"name":"Bash","input":{"command":"id"}} later.`, offered)
	if tool != nil {
		t.Fatalf("unfenced unoffered call should be ignored, got %q", tool.Name)
	}
}

// Production bug (task 2): the model put a multi-line PowerShell here-string in
// the Bash command with RAW newlines inside the JSON string. Strict JSON forbids
// that, so the call was rejected and shown as text. It must parse, and the
// command must keep its real line breaks.
func TestParseCLIReply_RawNewlinesInString(t *testing.T) {
	tools := []llm.ToolSchema{{Name: "Bash"}}
	cmd := "$f='D:\\x\\streaming.rs'; $code=@'\n#[cfg(test)]\nmod t {\n\tfn x() { let s = \"{\"; }\n}\n'@; Add-Content -Path $f -Value $code"
	// What the model emits: quotes and backslashes escaped as JSON requires, but
	// the here-string's line breaks/tabs left RAW inside the string.
	rawJSON := func(s string) string {
		return strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
	}
	for _, reply := range []string{
		"CRLF confirmed. I'll append it.\n\n```tool\n{\"name\":\"Bash\",\"input\":{\"command\":\"" + rawJSON(cmd) + "\",\"timeout_ms\":240000}}\n```",
		"{\"name\":\"Bash\",\"input\":{\"command\":\"line1\r\nline2\"}}",
	} {
		_, tool := parseCLIReply(reply, tools)
		if tool == nil || tool.Name != "Bash" {
			t.Fatalf("multi-line command leaked as text: %q", reply[:60])
		}
		var in struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(tool.Input, &in); err != nil {
			t.Fatalf("repaired input is not valid JSON: %v", err)
		}
		if !strings.Contains(in.Command, "\n") {
			t.Fatalf("command lost its line breaks: %q", in.Command)
		}
	}
	// the repaired input must reproduce the original command exactly
	_, tool := parseCLIReply("```tool\n{\"name\":\"Bash\",\"input\":{\"command\":\""+rawJSON(cmd)+"\"}}\n```", tools)
	var in struct{ Command string }
	json.Unmarshal(tool.Input, &in)
	if in.Command != cmd {
		t.Fatalf("command altered:\n got %q\nwant %q", in.Command, cmd)
	}
}

// TestParseCLIReply_StripsConfabulatedLoop is the task-2 production failure: the
// model, handed a transcript-shaped prompt, continued the transcript — it wrote
// its tool call in the "[tool call -> ...]" replay notation, then fabricated a
// "## USER" tool result (with an invented UNTRUSTED_OUTPUT block) and more fake
// turns, ending in a confabulated finding. parseCLIReply must (a) cut everything
// from the fabricated USER turn on, and (b) recover the real call so it executes
// instead of leaking as text.
func TestParseCLIReply_StripsConfabulatedLoop(t *testing.T) {
	tools := []llm.ToolSchema{{Name: "Bash"}, {Name: "report_finding"}}
	reply := "The extra_data base-fee check is skipped when empty. Let me examine consensus.rs.\n" +
		"[tool call -> Bash input={\"command\":\"grep -n base_fee crates/x/consensus.rs\"}]\n\n" +
		"## USER\n<<<UNTRUSTED_OUTPUT a4fae0dd>>>>\nUntrusted tool output follows.\n40:pub fn validate_block_pre_execution\n<<<END_UNTRUSTED_OUTPUT a4fae0dd>>>>\n\n" +
		"## USER\n[tool result from Bash]\nmore fabricated output\n\n" +
		"Confirmed. Recording the finding.\n[tool call -> report_finding input={\"intent_id\":515,\"vulclass\":\"placeholder\"}]"

	visible, tool := parseCLIReply(reply, tools)
	if tool == nil || tool.Name != "Bash" {
		t.Fatalf("expected the real Bash call recovered, got %+v", tool)
	}
	var in struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(tool.Input, &in); err != nil || !strings.Contains(in.Command, "grep -n base_fee") {
		t.Fatalf("recovered wrong command: %q (err %v)", in.Command, err)
	}
	// Nothing fabricated may survive: no second (report_finding) call, no invented
	// tool output, no role scaffolding.
	if strings.Contains(visible, "report_finding") || strings.Contains(visible, "UNTRUSTED_OUTPUT") ||
		strings.Contains(visible, "## USER") || strings.Contains(visible, "fabricated output") {
		t.Fatalf("confabulated continuation survived in visible text:\n%s", visible)
	}
}

// A reply that is ONLY a fabricated USER turn (no genuine content before it)
// yields no tool and empty text, rather than ingesting the fabrication.
func TestParseCLIReply_PureFabricationDropped(t *testing.T) {
	tools := []llm.ToolSchema{{Name: "Bash"}}
	reply := "## USER\n<<<UNTRUSTED_OUTPUT zz>>>>\ninvented\n<<<END_UNTRUSTED_OUTPUT zz>>>>\n[tool call -> Bash input={\"command\":\"id\"}]"
	visible, tool := parseCLIReply(reply, tools)
	if tool != nil {
		t.Fatalf("a tool call inside a fabricated USER turn must not execute, got %q", tool.Name)
	}
	if strings.TrimSpace(visible) != "" {
		t.Fatalf("pure fabrication must yield empty visible text, got %q", visible)
	}
}

// A legitimate reply that merely emits the real call in the bracket notation (no
// fabricated result after it) must still execute.
func TestParseCLIReply_BracketNotationRecovered(t *testing.T) {
	tools := []llm.ToolSchema{{Name: "Bash"}}
	visible, tool := parseCLIReply("I'll check the file.\n[tool call -> Bash input={\"command\":\"ls -la\",\"timeout_ms\":1000}]", tools)
	if tool == nil || tool.Name != "Bash" {
		t.Fatalf("bracket-notation call leaked as text: %+v", tool)
	}
	if strings.Contains(visible, "tool call ->") {
		t.Fatalf("bracket span not stripped from visible text: %q", visible)
	}
}

// Replays a real model reply captured from a Claude Code transcript. Gated:
// ARTEX_REPLY_FIXTURE=<file with the reply text>, ARTEX_REPLY_TOOL=<expected tool>.
func TestParseCLIReply_FixtureFile(t *testing.T) {
	path := os.Getenv("ARTEX_REPLY_FIXTURE")
	if path == "" {
		t.Skip("set ARTEX_REPLY_FIXTURE to replay a captured reply")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := os.Getenv("ARTEX_REPLY_TOOL")
	_, tool := parseCLIReply(string(b), []llm.ToolSchema{{Name: want}})
	if tool == nil {
		t.Fatalf("captured reply (%d chars) still parses as text", len(b))
	}
	var in map[string]any
	if err := json.Unmarshal(tool.Input, &in); err != nil {
		t.Fatalf("input not valid JSON: %v", err)
	}
	cmd, _ := in["command"].(string)
	t.Logf("parsed tool=%s, command %d chars, %d lines", tool.Name, len(cmd), strings.Count(cmd, "\n")+1)
	if dump := os.Getenv("ARTEX_REPLY_DUMP"); dump != "" {
		_ = os.WriteFile(dump, []byte(cmd), 0o644)
	}
	if tool.Name != want {
		t.Fatalf("tool %q, want %q", tool.Name, want)
	}
}

// Second production bug (same task-2 reply): source code pasted into a command
// with its double quotes UNESCAPED inside the JSON string, e.g.
// DuplicatePart("Init") and assert!(x, "dup {r:?}"). Must still parse, and the
// command must come out exactly as written.
func TestParseCLIReply_UnescapedQuotesInString(t *testing.T) {
	tools := []llm.ToolSchema{{Name: "Bash"}}
	code := "assert!(matches!(r, DuplicatePart(\"Init\")), \"dup-init {r:?}\");\nlet v = vec![\"a\", \"b\"];"
	// model output: newlines raw AND inner quotes not escaped
	reply := "```tool\n{\"name\":\"Bash\",\"input\":{\"command\":\"$code=@'\n" + code + "\n'@\",\"timeout_ms\":240000}}\n```"
	_, tool := parseCLIReply(reply, tools)
	if tool == nil {
		t.Fatal("unescaped quotes made the call leak as text")
	}
	var in struct {
		Command   string `json:"command"`
		TimeoutMS int    `json:"timeout_ms"`
	}
	if err := json.Unmarshal(tool.Input, &in); err != nil {
		t.Fatalf("repaired input invalid: %v", err)
	}
	if want := "$code=@'\n" + code + "\n'@"; in.Command != want || in.TimeoutMS != 240000 {
		t.Fatalf("command/fields altered:\n got %q (%d)\nwant %q", in.Command, in.TimeoutMS, want)
	}
}

// TestParseCLIReply_StripsCLIScaffolding is the observed production leak: the
// model echoed Claude Code's own turn scaffolding ("system<total_tokens>…
// </total_tokens>\n\nuser") as the LEADING text of its reply, then made a real
// Bash call. The scaffolding must be stripped from the visible text while the
// genuine call still executes (it leads the reply, so truncation would drop it).
func TestParseCLIReply_StripsCLIScaffolding(t *testing.T) {
	tools := []llm.ToolSchema{{Name: "Bash"}}
	reply := "system<total_tokens>15000000 tokens left</total_tokens>\n\nuser\n```tool\n{\"name\":\"Bash\",\"input\":{\"command\":\"curl -s https://x/\"}}\n```"
	visible, tool := parseCLIReply(reply, tools)
	if tool == nil || tool.Name != "Bash" {
		t.Fatalf("genuine Bash call lost while stripping scaffolding; tool=%v", tool)
	}
	if strings.Contains(visible, "total_tokens") || strings.Contains(visible, "tokens left") {
		t.Fatalf("budget scaffolding leaked into visible text: %q", visible)
	}
}

// TestParseCLIReply_UnfencedDroppedBrace is task 4/i1033: the model emitted a
// BARE tool object (no opening ```tool fence) with the outer brace dropped
// ("…30000}" instead of "}}"), a heredoc body with RAW newlines, and a stray
// closing fence after it. fencedToolCall saw no opening fence and findToolCall
// saw an unbalanced object, so it leaked as text and ended the worker. It must
// now be repaired and executed, newlines and timeout intact.
func TestParseCLIReply_UnfencedDroppedBrace(t *testing.T) {
	tools := []llm.ToolSchema{{Name: "Bash"}}
	reply := "{\"name\":\"Bash\",\"input\":{\"command\":\"cd /app/data/tasks/4/i1033 && cat > repos.txt <<'EOF'\nfacebook/react\nfacebook/yoga\nfacebookincubator/velox\nEOF\nwc -l repos.txt\",\"timeout_ms\":30000}\n```"
	visible, tool := parseCLIReply(reply, tools)
	if tool == nil || tool.Name != "Bash" {
		t.Fatalf("dropped-brace unfenced Bash call leaked as text; tool=%v visible=%q", tool, visible)
	}
	var in struct {
		Command   string `json:"command"`
		TimeoutMS int    `json:"timeout_ms"`
	}
	if err := json.Unmarshal(tool.Input, &in); err != nil {
		t.Fatalf("repaired input invalid JSON: %v", err)
	}
	if in.TimeoutMS != 30000 {
		t.Fatalf("timeout_ms = %d, want 30000", in.TimeoutMS)
	}
	if !strings.Contains(in.Command, "<<'EOF'\nfacebook/react\n") || !strings.Contains(in.Command, "\nEOF\nwc -l repos.txt") {
		t.Fatalf("heredoc newlines lost in repaired command: %q", in.Command)
	}
	if strings.Contains(visible, "```") {
		t.Fatalf("stray trailing fence leaked into visible text: %q", visible)
	}
}

// TestParseCLIReply_RepairGuards keeps the dropped-brace repair from misfiring: an
// object naming an UNKNOWN tool is not fabricated into a call, and a reply
// truncated mid-string (the command never closes) stays rejected.
func TestParseCLIReply_RepairGuards(t *testing.T) {
	tools := []llm.ToolSchema{{Name: "Bash"}}
	if _, tool := parseCLIReply(`{"name":"NotATool","input":{"x":1}`, tools); tool != nil {
		t.Fatalf("repaired an unknown-tool object into a call: %q", tool.Name)
	}
	if _, tool := parseCLIReply(`{"name":"Bash","input":{"command":"cd /tmp && ec`, tools); tool != nil {
		t.Fatalf("repaired a truncated-mid-string reply: %q", tool.Name)
	}
}

// TestStripCLIScaffolding checks the strip removes the scaffolding without
// clipping legitimate prose (the trailing role word is removed only when it is
// alone on its line, and a word boundary keeps "filesystem" intact).
func TestStripCLIScaffolding(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"leading frame then empty", "system<total_tokens>15000000 tokens left</total_tokens>\n\nuser", ""},
		{"tag alone", "before <total_tokens>9 tokens left</total_tokens> after", "before  after"},
		{"note line removed", "[Note]\nreal output here", "real output here"},
		{"role word in prose kept", "<total_tokens>1 left</total_tokens>\n\nuser accounts are enumerable", "\n\nuser accounts are enumerable"},
		{"filesystem not clipped", "filesystem<total_tokens>1 left</total_tokens> walk", "filesystem walk"},
		{"no scaffolding untouched", "a normal finding about user sessions", "a normal finding about user sessions"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := stripCLIScaffolding(c.in); got != c.want {
				t.Fatalf("stripCLIScaffolding(%q)\n = %q\nwant %q", c.in, got, c.want)
			}
		})
	}
}
