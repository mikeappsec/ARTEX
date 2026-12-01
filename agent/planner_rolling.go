package agent

import (
	"encoding/json"
	"os"
	"sort"
	"strings"

	"github.com/Autumn-27/norma/compaction"
	"github.com/Autumn-27/norma/llm"
)

// Rolling planner session.
//
// Every planner round used to start an empty conversation and re-send the whole
// situation overview (~40K chars, ~900 rounds a week measured), so each round
// paid a full cold-start write. Now a round continues the previous round's
// conversation and carries only the overview sections that changed; the
// unchanged ones are still in the conversation from an earlier round. With a
// prefix-caching provider the carried history is a cache read, not a write.
//
// A fresh round (full overview, empty history) is forced when the rolling
// session is plannerRollingRounds rounds old, when its history was compacted
// (an "unchanged since earlier" section could then be gone), when it grew past
// plannerRollingMaxTokens, when the system prompt changed, on the endgame or
// budget wrap-up round, and after a failed round.
const (
	plannerRollingRounds = 4
	// plannerRollingMaxTokens bounds the carried history (estimated tokens).
	// Every call of a continued round re-reads it, so past this size a fresh
	// round is cheaper. Measured live: at 60K a round-4 planner context reached
	// 139K tokens and the round cost about as much as a fresh one.
	plannerRollingMaxTokens = 40000
	plannerRollingEnv       = "ARTEX_PLANNER_ROLLING" // "0" / "false" = off
)

// plannerRolling is what one round leaves for the next.
type plannerRolling struct {
	msgs     []llm.Message
	overview map[string]string // overview section -> JSON as last sent
	rounds   int               // rounds in this rolling conversation
	systemFP string
}

func plannerRollingEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(plannerRollingEnv)))
	return v != "0" && v != "false" && v != "off"
}

// takeRolling removes and returns the task's rolling state (nil = none).
func (p *Planner) takeRolling(expID int64) *plannerRolling {
	p.rollMu.Lock()
	defer p.rollMu.Unlock()
	r := p.rolling[expID]
	delete(p.rolling, expID)
	return r
}

func (p *Planner) putRolling(expID int64, r *plannerRolling) {
	p.rollMu.Lock()
	defer p.rollMu.Unlock()
	if p.rolling == nil {
		p.rolling = map[int64]*plannerRolling{}
	}
	p.rolling[expID] = r
}

// continues reports whether this round may continue prev's conversation.
func (prev *plannerRolling) continues(systemFP string, wrapUp bool) bool {
	return prev != nil && plannerRollingEnabled() && !wrapUp &&
		prev.rounds < plannerRollingRounds && prev.systemFP == systemFP &&
		llm.LastBoundaryIndex(prev.msgs) < 0 &&
		compaction.EstimateTokens(prev.msgs) < plannerRollingMaxTokens
}

// overviewJSON renders each overview section to JSON, for comparing rounds.
func overviewJSON(data map[string]any) map[string]string {
	out := make(map[string]string, len(data))
	for k, v := range data {
		if b, err := json.Marshal(v); err == nil {
			out[k] = string(b)
		}
	}
	return out
}

// overviewDelta keeps only the sections of data that differ from what was sent
// before (prev), and lists the unchanged ones. A section that disappeared is
// sent as null so the planner does not keep reading its old value.
//
// A changed LIST section whose entries carry ids (facts, intents, findings,
// digests) is sent as only its new or changed entries plus the ids that left
// the list: those lists change a little every round, and re-sending them whole
// made a continued round's message nearly as large as a fresh one (measured
// 27-48K chars vs 52-78K). Operator sections are always sent whole, since
// their renderer relies on their shape.
func overviewDelta(prev, cur map[string]string, data map[string]any) (changed map[string]any, unchanged []string) {
	changed = map[string]any{}
	for k, js := range cur {
		switch {
		case prev[k] == js:
			unchanged = append(unchanged, k)
		case overviewOperatorKeys[k]:
			changed[k] = data[k]
		default:
			if d, ok := listDelta(prev[k], js); ok {
				changed[k] = d
			} else {
				changed[k] = data[k]
			}
		}
	}
	for k := range prev {
		if _, ok := cur[k]; !ok {
			changed[k] = nil
		}
	}
	sort.Strings(unchanged)
	return changed, unchanged
}

// overviewOperatorKeys are rendered as the operator section, typed by shape.
var overviewOperatorKeys = map[string]bool{"task": true, "goals": true, "hints": true}

// listDelta diffs two JSON arrays of objects keyed by "id". ok=false when either
// side is not such a list (the caller then sends the section whole).
func listDelta(prevJSON, curJSON string) (map[string]any, bool) {
	prev, ok1 := idEntries(prevJSON)
	cur, ok2 := idEntries(curJSON)
	if !ok1 || !ok2 {
		return nil, false
	}
	var curRaw []json.RawMessage
	_ = json.Unmarshal([]byte(curJSON), &curRaw)
	changed := []json.RawMessage{}
	seen := make(map[string]bool, len(cur.order))
	for i, id := range cur.order {
		seen[id] = true
		if prev.byID[id] != cur.byID[id] {
			changed = append(changed, curRaw[i])
		}
	}
	removed := []json.RawMessage{}
	for _, id := range prev.order {
		if !seen[id] {
			removed = append(removed, json.RawMessage(id))
		}
	}
	return map[string]any{"new_or_changed": changed, "no_longer_listed_ids": removed}, true
}

type idList struct {
	order []string          // ids in list order (as JSON literals)
	byID  map[string]string // id -> entry JSON
}

func idEntries(js string) (idList, bool) {
	var raw []json.RawMessage
	if js == "" || json.Unmarshal([]byte(js), &raw) != nil {
		return idList{}, false
	}
	l := idList{byID: make(map[string]string, len(raw))}
	for _, r := range raw {
		var obj map[string]json.RawMessage
		if json.Unmarshal(r, &obj) != nil || obj["id"] == nil {
			return idList{}, false
		}
		id := string(obj["id"])
		l.order = append(l.order, id)
		l.byID[id] = string(r)
	}
	return l, true
}

// overviewDeltaNote heads a continued round's overview.
func overviewDeltaNote(unchanged []string) string {
	var b strings.Builder
	b.WriteString("\n\n[Overview update: this conversation continues from your previous planning round. Only what changed since then is included below. ")
	if len(unchanged) > 0 {
		b.WriteString("These sections are unchanged and still exactly as shown earlier in this conversation: " + strings.Join(unchanged, ", ") + ". ")
	}
	b.WriteString("A list section shown as {new_or_changed, no_longer_listed_ids} carries only its new or changed entries; its other entries are as shown earlier, and the listed ids have left that list (e.g. an intent that is no longer running).]")
	return b.String()
}
