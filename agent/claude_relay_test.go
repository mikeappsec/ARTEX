package agent

import (
	"reflect"
	"sort"
	"testing"
)

func TestSanitizeRelayExtra(t *testing.T) {
	const uuid = "12345678-1234-4123-8123-1234567890ab"
	ok := []struct {
		name string
		in   []string
		want []string
	}{
		{"none", nil, []string{}},
		{"stateless", []string{"--no-session-persistence"}, []string{"--no-session-persistence"}},
		{"session-id", []string{"--session-id", uuid}, []string{"--session-id", uuid}},
		{"resume", []string{"--resume", uuid}, []string{"--resume", uuid}},
	}
	for _, tc := range ok {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sanitizeRelayExtra(tc.in)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(tc.want) || (len(got) > 0 && !reflect.DeepEqual(got, tc.want)) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}

	// A token holder must not be able to re-arm the CLI with filesystem/tool/MCP
	// flags, swap the system-prompt source, or smuggle a bad session id.
	bad := map[string][]string{
		"add-dir":              {"--add-dir", "/"},
		"tools":                {"--tools", "Bash"},
		"mcp-config":           {"--mcp-config", "/tmp/x.json"},
		"system-prompt-file":   {"--system-prompt-file", "/etc/passwd"},
		"setting-sources":      {"--setting-sources", "user"},
		"dangerous-skip":       {"--dangerously-skip-permissions"},
		"resume-missing-value": {"--resume"},
		"resume-bad-uuid":      {"--resume", "../../etc/passwd"},
		"session-bad-uuid":     {"--session-id", "not-a-uuid"},
		"injected-after-good":  {"--no-session-persistence", "--add-dir", "/"},
	}
	for name, in := range bad {
		t.Run("reject/"+name, func(t *testing.T) {
			if got, err := sanitizeRelayExtra(in); err == nil {
				t.Fatalf("expected rejection, got %v", got)
			}
		})
	}
}

func TestSanitizeRelayEnv(t *testing.T) {
	got, err := sanitizeRelayEnv(map[string]string{
		"DISABLE_PROMPT_CACHING":       "1",
		"CLAUDE_CODE_DISABLE_THINKING": "1",
		"MAX_THINKING_TOKENS":          "0",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sort.Strings(got)
	want := []string{"CLAUDE_CODE_DISABLE_THINKING=1", "DISABLE_PROMPT_CACHING=1", "MAX_THINKING_TOKENS=0"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	for name, env := range map[string]map[string]string{
		"disallowed-key":  {"PATH": "/evil"},
		"api-key-inject":  {"ANTHROPIC_API_KEY": "sk-x"},
		"oversized-value": {"MAX_THINKING_TOKENS": "01234567890123456789"},
	} {
		t.Run("reject/"+name, func(t *testing.T) {
			if _, err := sanitizeRelayEnv(env); err == nil {
				t.Fatalf("expected rejection for %s", name)
			}
		})
	}
}

func TestEnvSliceToMapRoundTrip(t *testing.T) {
	in := []string{"DISABLE_PROMPT_CACHING=1", "MAX_THINKING_TOKENS=0"}
	m := envSliceToMap(in)
	if m["DISABLE_PROMPT_CACHING"] != "1" || m["MAX_THINKING_TOKENS"] != "0" {
		t.Fatalf("round trip lost data: %v", m)
	}
	if envSliceToMap(nil) != nil {
		t.Fatalf("nil input should map to nil")
	}
}
