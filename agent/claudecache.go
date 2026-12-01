// Cross-session prompt caching for claude-cli.
//
// claudesession.go makes each ARTEX session reuse one Claude Code conversation,
// so turns 2..N read their history from the prompt cache. That still leaves the
// FIRST turn of every new conversation (each worker run, each chat message, each
// restart after compaction) writing the whole prompt, which is mostly the same
// role instructions and tool catalogue every time.
//
// Claude Code caches its system prompt, and that cache is shared across
// separate processes and sessions when the text is byte-identical (measured:
// a second, unrelated process read 10.8K tokens of an identical system prompt
// from the cache). So the parts of ARTEX's request that repeat across runs go
// into the system prompt, passed with --system-prompt-file:
//
//	[bare-model preamble + tool protocol]   constant
//	[shared prefix of ARTEX's static system prompt]   learned per agent type
//	[tool catalogue]   identical for every run of the same agent
//
// and only the per-run remainder (e.g. a worker's claimed intent, its target
// assets, its run directories) goes into the first user message.
//
// ARTEX's per-run data is appended to the END of its system prompts (the role
// templates contain no per-run variables), so the shared part is the longest
// common prefix of successive runs' system prompts for the same agent type. It
// is learned rather than hard-coded, so edited templates and new agents work
// too: run 1 seeds it, run 2 narrows it to what really repeats, run 3+ hit.
package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Autumn-27/norma/llm"
)

// minSharedChars is the smallest shared prefix worth splitting out. Below this
// (~1K tokens, the API's minimum cacheable size) it cannot be cached on its own.
const minSharedChars = 4000

// familyProbeChars: the start of a static system prompt identifies its agent
// type (worker / planner / pentest / ...), which keys the learned prefix.
const familyProbeChars = 256

// widenAfterRuns is how many consecutive runs must agree on a LONGER common
// prefix than the learned one before it widens to that. Without widening, one
// unusual run (a task with other constraints, a prompt edit) would shrink the
// shared part for good; requiring a streak keeps two interleaved tasks from
// flipping it back and forth, and every flip is a fresh cache write.
const widenAfterRuns = 3

// prefixFamily is the learning state of one agent type.
type prefixFamily struct {
	candidate string // learned shared prefix (persisted)
	last      string // previous run's static prompt
	streak    int    // consecutive runs whose common prefix beat candidate
}

var sharedPrefixes = struct {
	sync.Mutex
	m    map[string]*prefixFamily
	load sync.Once
}{m: map[string]*prefixFamily{}}

// sharedPrefixesFile keeps the learned prefixes across backend restarts, so the
// first workers after a restart still hit the cross-session cache.
func sharedPrefixesFile() string {
	return filepath.Join(claudeSessionsRoot(), "shared-prefixes.json")
}

// loadSharedPrefixes / saveSharedPrefixes run with sharedPrefixes locked.
func loadSharedPrefixes() {
	raw, err := os.ReadFile(sharedPrefixesFile())
	if err != nil {
		return
	}
	var m map[string]string
	if json.Unmarshal(raw, &m) == nil {
		for k, v := range m {
			sharedPrefixes.m[k] = &prefixFamily{candidate: v}
		}
	}
}

func saveSharedPrefixes() {
	m := make(map[string]string, len(sharedPrefixes.m))
	for k, f := range sharedPrefixes.m {
		m[k] = f.candidate
	}
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	path := sharedPrefixesFile()
	if os.MkdirAll(filepath.Dir(path), 0o755) != nil {
		return
	}
	if os.WriteFile(path+".tmp", b, 0o600) == nil {
		_ = os.Rename(path+".tmp", path)
	}
}

func familyKey(static string) string {
	probe := static
	if len(probe) > familyProbeChars {
		probe = probe[:familyProbeChars]
	}
	sum := sha256.Sum256([]byte(probe))
	return hex.EncodeToString(sum[:8])
}

// lcp returns the longest common prefix of a and b.
func lcp(a, b string) string {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return a[:i]
}

// learnPrefix returns the family's new shared prefix after seeing static: the
// common prefix with what was learned (narrowing), relearned from scratch when
// that drops below minSharedChars, and widened to the common prefix of the
// recent runs once widenAfterRuns consecutive runs agree on more.
func learnPrefix(f *prefixFamily, static string) string {
	if f.last != "" {
		if recent := lcp(f.last, static); len(recent) > len(f.candidate) {
			f.streak++
			if f.streak >= widenAfterRuns-1 { // streak counts pairs: N runs = N-1 pairs
				f.streak = 0
				return recent
			}
		} else {
			f.streak = 0
		}
	}
	c := lcp(f.candidate, static)
	if len(c) < minSharedChars {
		// The family drifted (e.g. its template was edited): relearn.
		return static
	}
	return c
}

// sharedSystemSplit splits a static system prompt into the part shared with
// previous runs of the same agent type (cacheable across sessions) and the
// per-run rest. shared+rest == static always.
func sharedSystemSplit(static string) (shared, rest string) {
	if len(static) < minSharedChars {
		return "", static
	}
	key := familyKey(static)
	sharedPrefixes.Lock()
	sharedPrefixes.load.Do(loadSharedPrefixes)
	f := sharedPrefixes.m[key]
	if f == nil {
		f = &prefixFamily{candidate: static}
		sharedPrefixes.m[key] = f
	}
	before := f.candidate
	f.candidate = learnPrefix(f, static)
	f.last = static
	if f.candidate != before {
		saveSharedPrefixes()
	}
	candidate := f.candidate
	sharedPrefixes.Unlock()

	// Cut back to a paragraph boundary so the split never lands mid-sentence
	// and stays stable when the per-run tail differs only slightly.
	cut := strings.LastIndex(candidate, "\n\n")
	if cut < minSharedChars || !strings.HasPrefix(static, candidate[:cut]) {
		return "", static
	}
	return static[:cut], static[cut:]
}

// buildFreshTurn builds the system prompt and first user message for a new
// conversation: everything that repeats across runs in the system prompt,
// only per-run content in the user message.
func buildFreshTurn(req llm.CompletionRequest) (system, user string) {
	static, dynamic := splitSystem(req)
	shared, rest := sharedSystemSplit(static)

	var s strings.Builder
	s.WriteString(claudeSystemPreamble)
	s.WriteString("\n\n")
	s.WriteString(claudeToolProtocol)
	if shared != "" {
		s.WriteString("\n\n# System instructions\n\n")
		s.WriteString(shared)
	}
	if len(req.Tools) > 0 {
		s.WriteString("\n\n# Available tools\n\n")
		writeToolCatalog(&s, req.Tools)
	}

	var u strings.Builder
	if r := strings.TrimSpace(rest); r != "" {
		if shared != "" {
			u.WriteString("# System instructions (continued)\n\n")
		} else {
			u.WriteString("# System instructions\n\n")
		}
		u.WriteString(r)
		u.WriteString("\n\n")
	}
	u.WriteString("# Conversation so far\n\n")
	names := toolNames(req.Messages)
	for _, m := range req.Messages {
		writeTranscriptMessage(&u, m, names)
	}
	if dynamic != "" {
		u.WriteString("# Current context (part of the system instructions)\n\n")
		u.WriteString(dynamic)
		u.WriteString("\n\n")
	}
	u.WriteString("# Your turn\n\n")
	u.WriteString("Produce only your next assistant turn, following the tool protocol.")
	return s.String(), u.String()
}
