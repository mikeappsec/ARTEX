package agent

import (
	"strings"
	"testing"
)

func TestTrimOverviewForWorker(t *testing.T) {
	list := func(n int, field string, size int) []map[string]any {
		out := make([]map[string]any, n)
		for i := range out {
			out[i] = map[string]any{"id": i, field: strings.Repeat("x", size)}
		}
		return out
	}
	findings := list(10, "summary", 1200)
	data := map[string]any{
		"goals":               []map[string]any{{"id": 1, "text": "get admin"}},
		"cold_digests":        list(15, "body", 1000),
		"cold_digests_more":   []int64{1, 2},
		"recent_done_intents": list(12, "summary", 800),
		"recent_facts":        list(20, "summary", 160),
		"finding_list":        findings,
		"stagnation_warning":  map[string]any{"directions": []string{"a"}},
		"related_tasks":       list(10, "summary", 2000),
	}
	trimOverviewForWorker(data)

	for key, want := range map[string]int{
		"cold_digests": workerOverviewDigests, "recent_done_intents": workerOverviewDoneIntents,
		"recent_facts": workerOverviewFacts, "finding_list": workerOverviewFindings,
	} {
		if got := len(data[key].([]map[string]any)); got != want {
			t.Errorf("%s: %d entries, want %d", key, got, want)
		}
	}
	if s := data["finding_list"].([]map[string]any)[0]["summary"].(string); len([]rune(s)) > workerOverviewFindingChars+1 {
		t.Errorf("finding summary not shortened: %d runes", len([]rune(s)))
	}
	if len(findings[0]["summary"].(string)) != 1200 {
		t.Error("trimming must not modify the shared finding maps")
	}
	for _, gone := range []string{"stagnation_warning", "cold_digests_more"} {
		if _, ok := data[gone]; ok {
			t.Errorf("%s is planner-only and should be dropped", gone)
		}
	}
	if _, ok := data["related_tasks"].(string); !ok {
		t.Error("a large related-task blackboard should be replaced by a note")
	}
	if len(data["goals"].([]map[string]any)) != 1 {
		t.Error("operator sections must be untouched")
	}

	small := map[string]any{"related_tasks": list(1, "summary", 100)}
	trimOverviewForWorker(small)
	if _, ok := small["related_tasks"].([]map[string]any); !ok {
		t.Error("a small related-task blackboard should be kept")
	}
}
