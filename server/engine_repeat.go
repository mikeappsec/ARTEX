package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
)

// repeatCallLimit is how many times one tool call (same tool, same input) may run
// in a single worker run; the next identical call is refused. Two runs allow one
// honest retry (a flaky network, a fixed precondition); a third verbatim repeat
// is a loop, and each repeat re-adds its full output to the context.
const repeatCallLimit = 2

// repeatExempt are tools whose identical calls are normal: polling (sleep, a
// mailbox, background-task status, an interactive shell) and re-reading a file or
// directory after it changed.
var repeatExempt = map[string]bool{
	"Sleep": true, "read_mailbox": true, "TaskOutput": true, "TaskList": true,
	"TaskStop": true, "Monitor": true, "Read": true, "LS": true,
}

// repeatGuard counts identical tool calls within one worker run. Tool calls of
// one turn may run concurrently, hence the lock.
type repeatGuard struct {
	mu   sync.Mutex
	seen map[[32]byte]int
}

func newRepeatGuard() *repeatGuard { return &repeatGuard{seen: map[[32]byte]int{}} }

// allow records one call and reports whether it may run.
func (g *repeatGuard) allow(name string, input []byte) bool {
	if g == nil || repeatExempt[name] || strings.HasPrefix(name, "shell_") {
		return true
	}
	// Compact the JSON so whitespace differences do not hide a repeat.
	var buf bytes.Buffer
	if json.Compact(&buf, input) != nil {
		buf.Reset()
		buf.Write(input)
	}
	key := sha256.Sum256(append([]byte(name+"\x00"), buf.Bytes()...))
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seen[key]++
	return g.seen[key] <= repeatCallLimit
}

// repeatRefusal replaces the result of a refused repeat.
const repeatRefusal = "[Repeated call refused] This exact tool call (same tool, same input) already ran twice in this intent, so it was not run again: its earlier results are above in your conversation. " +
	"Use them, or change the approach (different input, a different tool, or a different technique). If this direction is exhausted, record your conclusion with record_fact and finish."
