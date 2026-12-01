package server

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

func asstTurn(text string, tools ...string) llm.Message {
	m := llm.Message{Role: llm.RoleAssistant}
	if text != "" {
		m.Content = append(m.Content, llm.TextBlock(text))
	}
	for i, n := range tools {
		m.Content = append(m.Content, llm.ContentBlock{Type: llm.BlockToolUse, ID: n + string(rune('a'+i)), Name: n, Input: []byte(`{}`)})
	}
	return m
}

func TestStopNudgesOnceWhenNothingWrittenBack(t *testing.T) {
	ctx := context.Background()
	h := steerHooks{writeNudged: &atomic.Bool{}, nudges: &atomic.Int64{}, limit: defaultEmptyTurnNudges}
	ended := []llm.Message{llm.UserText("go"), asstTurn("", "Bash"), llm.UserText("output"), asstTurn("Next I will scan port 8443.")}

	_, blocking, _ := h.Stop(ctx, ended)
	if len(blocking) != 1 || !strings.Contains(blocking[0], "No write-back reminder") {
		t.Fatalf("a text-only ending with nothing written back should be nudged: %v", blocking)
	}
	if _, blocking, _ = h.Stop(ctx, ended); blocking != nil {
		t.Fatalf("the reminder is given once per intent: %v", blocking)
	}

	fresh := steerHooks{writeNudged: &atomic.Bool{}}
	wrote := []llm.Message{llm.UserText("go"), asstTurn("", "record_fact"), llm.UserText("ok"), asstTurn("Done: port 8443 is closed.")}
	if _, blocking, _ = fresh.Stop(ctx, wrote); blocking != nil {
		t.Fatalf("a run that wrote back must end normally: %v", blocking)
	}
	if _, blocking, _ = (steerHooks{}).Stop(ctx, ended); blocking != nil {
		t.Fatalf("no reminder when the layer is off: %v", blocking)
	}
}

func TestRepeatGuard(t *testing.T) {
	g := newRepeatGuard()
	call := []byte(`{"command": "curl -s https://t.example/"}`)
	same := []byte(`{"command":"curl -s https://t.example/"}`) // whitespace only
	if !g.allow("Bash", call) || !g.allow("Bash", same) {
		t.Fatal("the first two identical calls run")
	}
	if g.allow("Bash", call) {
		t.Fatal("the third identical call is refused")
	}
	if !g.allow("Bash", []byte(`{"command":"curl -s https://t.example/login"}`)) {
		t.Fatal("a different input is a different call")
	}
	for range 5 {
		if !g.allow("Sleep", []byte(`{"seconds":30}`)) || !g.allow("shell_read", []byte(`{"id":1}`)) {
			t.Fatal("polling tools are exempt")
		}
	}
	var nilGuard *repeatGuard
	if !nilGuard.allow("Bash", call) {
		t.Fatal("a nil guard allows everything")
	}

	h := steerHooks{drain: func() (string, bool) { return "", false }, repeats: newRepeatGuard()}
	for i := range 3 {
		block, msg, _ := h.PreToolUse(context.Background(), "Bash", call)
		if want := i == 2; block != want || (block && !strings.Contains(msg, "Repeated call refused")) {
			t.Fatalf("call %d: block=%v msg=%q", i+1, block, msg)
		}
	}
}
