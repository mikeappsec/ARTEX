package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

func TestOverviewDelta(t *testing.T) {
	round1 := map[string]any{"goals": []string{"g1"}, "recent_facts": []string{"f1"}, "stagnation_warning": "x"}
	round2 := map[string]any{"goals": []string{"g1"}, "recent_facts": []string{"f1", "f2"}}
	changed, unchanged := overviewDelta(overviewJSON(round1), overviewJSON(round2), round2)
	if len(unchanged) != 1 || unchanged[0] != "goals" {
		t.Fatalf("unchanged = %v, want [goals]", unchanged)
	}
	if _, ok := changed["recent_facts"]; !ok {
		t.Fatal("a changed section must be sent")
	}
	if v, ok := changed["stagnation_warning"]; !ok || v != nil {
		t.Fatal("a section that disappeared must be sent as null")
	}
	if _, ok := changed["goals"]; ok {
		t.Fatal("an unchanged section must not be re-sent")
	}
	if note := overviewDeltaNote(unchanged); !strings.Contains(note, "goals") || !strings.Contains(note, "unchanged") {
		t.Fatalf("note should name the unchanged sections: %q", note)
	}
}

// A list of id-keyed entries is sent as only its new/changed entries plus the
// ids that left it; operator sections are always sent whole.
func TestOverviewDeltaListEntries(t *testing.T) {
	fact := func(id int, s string) map[string]any { return map[string]any{"id": id, "summary": s} }
	r1 := map[string]any{
		"recent_facts": []map[string]any{fact(1, "a"), fact(2, "b"), fact(3, "c")},
		"hints":        []map[string]any{{"id": 9, "text": "h"}},
	}
	r2 := map[string]any{
		"recent_facts": []map[string]any{fact(4, "d"), fact(1, "a"), fact(2, "B")},
		"hints":        []map[string]any{{"id": 9, "text": "h2"}},
	}
	changed, _ := overviewDelta(overviewJSON(r1), overviewJSON(r2), r2)
	d, ok := changed["recent_facts"].(map[string]any)
	if !ok {
		t.Fatalf("recent_facts should be an entry delta, got %T", changed["recent_facts"])
	}
	b, _ := json.Marshal(d)
	got := string(b)
	for _, want := range []string{`"id":4`, `"summary":"B"`, `"no_longer_listed_ids":[3]`} {
		if !strings.Contains(got, want) {
			t.Fatalf("delta %s missing %s", got, want)
		}
	}
	if strings.Contains(got, `"summary":"a"`) {
		t.Fatalf("an unchanged entry must not be re-sent: %s", got)
	}
	if _, ok := changed["hints"].([]map[string]any); !ok {
		t.Fatalf("operator section must be sent whole with its original shape, got %T", changed["hints"])
	}
	if _, ok := listDelta(`[1,2]`, `[1,3]`); ok {
		t.Fatal("a list without id-keyed objects is not entry-diffed")
	}
}

func TestPlannerRollingContinues(t *testing.T) {
	msgs := []llm.Message{llm.UserText("round 1"), {Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("planned")}}}
	ok := &plannerRolling{msgs: msgs, rounds: 1, systemFP: "S"}
	if !ok.continues("S", false) {
		t.Fatal("a young, small, uncompacted session with the same system prompt continues")
	}
	var none *plannerRolling
	for name, fresh := range map[string]bool{
		"no previous round":     none.continues("S", false),
		"system prompt changed": ok.continues("OTHER", false),
		"wrap-up round":         ok.continues("S", true),
		"too many rounds":       (&plannerRolling{msgs: msgs, rounds: plannerRollingRounds, systemFP: "S"}).continues("S", false),
		"too large": (&plannerRolling{msgs: []llm.Message{llm.UserText(strings.Repeat("x", plannerRollingMaxTokens*4+4))},
			rounds: 1, systemFP: "S"}).continues("S", false),
	} {
		if fresh {
			t.Errorf("%s: must start a fresh round", name)
		}
	}
	t.Setenv(plannerRollingEnv, "0")
	if ok.continues("S", false) {
		t.Fatal("ARTEX_PLANNER_ROLLING=0 turns it off")
	}
}
