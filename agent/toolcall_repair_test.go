package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// Third production bug (task 3, intent 300): the model dropped the final
// closing brace of the call. The fenced call must be completed and run.
func TestParseCLIReply_MissingClosingBrace(t *testing.T) {
	reply := "```tool\n{\"name\":\"Bash\",\"input\":{\"command\":\"cd /d/x 2>/dev/null || cd \\\"D:/x\\\"; pwd; curl.exe -s -w '\\\\nHTTP %{http_code}\\\\n' https://example.test/health\",\"timeout_ms\":60000}\n```"
	_, tool := parseCLIReply(reply, []llm.ToolSchema{{Name: "Bash"}})
	if tool == nil || tool.Name != "Bash" {
		t.Fatal("call with a dropped closing brace leaked as text")
	}
	var in struct {
		Command   string `json:"command"`
		TimeoutMS int    `json:"timeout_ms"`
	}
	if err := json.Unmarshal(tool.Input, &in); err != nil || in.TimeoutMS != 60000 ||
		in.Command != `cd /d/x 2>/dev/null || cd "D:/x"; pwd; curl.exe -s -w '\nHTTP %{http_code}\n' https://example.test/health` {
		t.Fatalf("input altered: %q %d %v", in.Command, in.TimeoutMS, err)
	}
}

// A call cut off INSIDE the command string must never be "completed": that
// would execute a truncated command.
func TestParseCLIReply_TruncatedInsideStringNotCompleted(t *testing.T) {
	reply := "```tool\n{\"name\":\"Bash\",\"input\":{\"command\":\"rm -rf /tmp/scan-out && echo do"
	if _, tool := parseCLIReply(reply, []llm.ToolSchema{{Name: "Bash"}}); tool != nil {
		t.Fatalf("truncated command was completed and would run: %s", tool.Input)
	}
}

// A malformed call gets ONE corrective re-ask in the same conversation; the
// re-sent call is what the harness receives.
func TestInvokeAndParse_RetriesMalformedCall(t *testing.T) {
	var calls []llm.CompletionRequest
	replies := []string{
		"```tool\n{\"name\":\"Bash\" \"input\":{}}\n```", // broken: missing comma
		"```tool\n{\"name\":\"Bash\",\"input\":{\"command\":\"pwd\"}}\n```",
	}
	fake := func(_ context.Context, r llm.CompletionRequest) (string, llm.Usage, error) {
		calls = append(calls, r)
		return replies[len(calls)-1], llm.Usage{OutputTokens: 10}, nil
	}
	req := llm.CompletionRequest{Tools: []llm.ToolSchema{{Name: "Bash"}}, Messages: []llm.Message{llm.UserText("go")}}
	_, tools, usage, err := invokeAndParse(context.Background(), "test", fake, req)
	if err != nil || len(tools) != 1 || tools[0].Name != "Bash" {
		t.Fatalf("retry did not recover the call: tools=%v err=%v", tools, err)
	}
	if len(calls) != 2 || usage.OutputTokens != 20 {
		t.Fatalf("want exactly one retry with summed usage, got %d calls usage=%+v", len(calls), usage)
	}
	r2 := calls[1].Messages
	if len(r2) != 3 || r2[1].Role != llm.RoleAssistant || !strings.Contains(r2[2].Text(), "could not be parsed (invalid JSON") {
		t.Fatalf("retry request should carry the bad reply + a nudge naming the JSON error: %+v", r2)
	}
	if len(req.Messages) != 1 {
		t.Fatal("caller's request must not be mutated")
	}
}

// Plain prose (no tool attempt) is never retried.
func TestInvokeAndParse_NoRetryForPlainText(t *testing.T) {
	n := 0
	fake := func(_ context.Context, _ llm.CompletionRequest) (string, llm.Usage, error) {
		n++
		return "Recon finished; nothing else to do.", llm.Usage{}, nil
	}
	_, tools, _, _ := invokeAndParse(context.Background(), "test", fake, llm.CompletionRequest{Tools: []llm.ToolSchema{{Name: "Bash"}}})
	if len(tools) != 0 || n != 1 {
		t.Fatalf("plain text must pass through without a retry (calls=%d)", n)
	}
}
