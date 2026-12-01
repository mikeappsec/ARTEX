//go:build windows

package tool

import (
	"context"
	"strings"
	"testing"
	"time"
)

// ARTEX patch: on Windows the Bash tool must run real bash (Git Bash), so the
// bash syntax models write actually works, including the constructs that
// PowerShell 5.1 rejects outright (||, 2>/dev/null, head, /d/... paths).
func TestBashToolRunsGitBashOnWindows(t *testing.T) {
	if windowsBash() == "" {
		t.Skip("Git Bash not installed on this machine")
	}
	if ShellKind() != "bash" {
		t.Fatalf("ShellKind = %q, want bash", ShellKind())
	}
	cmd := `cd /nonexistent 2>/dev/null || cd /c; printf 'a\nb\nc\n' | head -2 | tr '\n' ','; ` +
		`[ -n "$BASH_VERSION" ] && echo " bash=${BASH_VERSION%%.*}"; command -v curl >/dev/null && echo curl-ok`
	res, err := runBashSync(context.Background(), nil, cmd, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, b := range res.Content {
		sb.WriteString(b.Text)
	}
	out := sb.String()
	for _, want := range []string{"a,b,", "bash=", "curl-ok"} {
		if !strings.Contains(out, want) {
			t.Errorf("bash syntax did not run as bash; missing %q in output:\n%s", want, out)
		}
	}
	if strings.Contains(strings.ToLower(out), "not a valid statement separator") {
		t.Fatal("command still went through PowerShell")
	}
}
