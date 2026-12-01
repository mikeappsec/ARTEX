package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"

	"github.com/Autumn-27/artex/db"
)

// Shared PoC library tools. A PoC is a custom tool (system=false) flagged
// is_poc=true, carrying CVE metadata and a script body in its exec spec
// (kind=script → Python code, kind=command → shell command). These three tools
// let any bound agent — a task worker/pentest run, or the chat agent — discover
// and use the cross-task library:
//
//	find_poc(query)       browse the library by CVE / product / tag / keyword
//	get_poc(key)          read one PoC's script so the agent can adapt + run it
//	run_poc(key, params)  execute a PoC server-side through the custom-tool
//	                      executor (same target gate / timeout / egress as Bash)
//
// The library is for authorized, in-scope testing: run_poc routes command PoCs
// through the same target gate as every other command, so an out-of-scope target
// is blocked exactly as it would be for Bash.

// pocSummary is the compact per-PoC view find_poc returns (no script body).
func pocSummary(t *db.Tool) map[string]any {
	m := map[string]any{"key": t.Key, "kind": t.Kind, "description": t.Description}
	if t.CVE != "" {
		m["cve"] = t.CVE
	}
	if t.Product != "" {
		m["product"] = t.Product
	}
	if len(t.Tags) > 0 {
		m["tags"] = t.Tags
	}
	if len(t.Refs) > 0 {
		m["refs"] = t.Refs
	}
	return m
}

// pocBody extracts the human-readable script body from a PoC's exec spec.
func pocBody(t *db.Tool) (body, howToRun string) {
	var e struct {
		Command string `json:"command"`
		Code    string `json:"code"`
		Method  string `json:"method"`
		URL     string `json:"url"`
	}
	_ = json.Unmarshal(t.Exec, &e)
	switch t.Kind {
	case "script":
		return e.Code, "Python script. Adapt the target/parameters, then run it, or call run_poc with params to run it as-is."
	case "command":
		return e.Command, "Shell command template ({name} placeholders filled from params). Call run_poc with params, or adapt and run via Bash."
	case "http":
		return fmt.Sprintf("%s %s", e.Method, e.URL), "HTTP request template. Call run_poc with params to send it."
	default:
		return string(t.Exec), ""
	}
}

func (s *Server) toolFindPoc() actool.CoreTool {
	return roTool("find_poc",
		"Search the shared PoC library (CVE PoCs / exploit scripts shared across tasks and chat) for entries matching a CVE id, product, tag, or keyword. Use this during recon or exploitation to check whether a ready PoC exists before writing one. Returns matches as {key, cve, product, description, kind, tags, refs} (no script body — use get_poc or run_poc with the key). An empty query lists the whole library.",
		objSchema(map[string]any{
			"query": strParam("CVE id, product name, tag, or keyword, e.g. 'CVE-2021-44228', 'log4j', 'jndi'. Empty = list all."),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Query string `json:"query"`
			}
			_ = json.Unmarshal(in, &a)
			if s.m == nil || s.m.pg == nil {
				return actool.Errorf("PoC library is not available: database not initialized"), nil
			}
			pocs, err := s.m.pg.ListPoCs(a.Query)
			if err != nil {
				return actool.Errorf("find_poc failed: " + err.Error()), nil
			}
			out := make([]map[string]any, 0, len(pocs))
			for _, t := range pocs {
				out = append(out, pocSummary(t))
			}
			b, _ := json.Marshal(map[string]any{"count": len(out), "pocs": out})
			return actool.Text(string(b)), nil
		})
}

func (s *Server) toolGetPoc() actool.CoreTool {
	return roTool("get_poc",
		"Fetch one PoC from the shared library by key (as returned by find_poc): its CVE metadata plus the script body, so you can read and adapt it to the target before running it (write it to the task working directory and run via Bash, or call run_poc to run it as-is). Returns {key, cve, product, kind, description, tags, refs, body, how_to_run}.",
		objSchema(map[string]any{
			"key": strParam("the PoC's key, from find_poc"),
		}, "key"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Key string `json:"key"`
			}
			_ = json.Unmarshal(in, &a)
			if s.m == nil || s.m.pg == nil {
				return actool.Errorf("PoC library is not available: database not initialized"), nil
			}
			t, err := s.m.pg.GetPoC(strings.TrimSpace(a.Key))
			if err != nil {
				return actool.Errorf("get_poc failed: " + err.Error()), nil
			}
			if t == nil {
				return actool.Errorf("no enabled PoC with key " + a.Key + " (use find_poc to list the library)"), nil
			}
			body, how := pocBody(t)
			res := pocSummary(t)
			res["body"] = body
			res["how_to_run"] = how
			b, _ := json.Marshal(res)
			return actool.Text(string(b)), nil
		})
}

// toolRunPoc executes a PoC through the existing custom-tool executor, so a
// command PoC passes the target gate and every PoC inherits the Bash safety
// floor / timeout / egress governor. Built with actool.Build (not wrTool) because
// it needs the ToolContext to run in the task's working directory.
func (s *Server) toolRunPoc() actool.CoreTool {
	return actool.Build(actool.Spec{
		Name:        "run_poc",
		Description: "Run a PoC from the shared library by key (from find_poc). command PoCs fill {name} placeholders from params and run through the same target gate as Bash (out-of-scope targets are blocked); script PoCs run the Python body; http PoCs send the templated request. Pass params for the PoC's placeholders/parameters. For a PoC that needs code changes, use get_poc and run your adapted copy via Bash instead.",
		Schema: objSchema(map[string]any{
			"key":    strParam("the PoC's key, from find_poc"),
			"params": map[string]any{"type": "object", "description": "parameters for the PoC (fills {name} placeholders / passed to the script). Optional."},
		}, "key"),
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: func(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
			var a struct {
				Key    string         `json:"key"`
				Params map[string]any `json:"params"`
			}
			_ = json.Unmarshal(in, &a)
			if s.m == nil || s.m.pg == nil {
				return actool.Errorf("PoC library is not available: database not initialized"), nil
			}
			t, err := s.m.pg.GetPoC(strings.TrimSpace(a.Key))
			if err != nil {
				return actool.Errorf("run_poc failed: " + err.Error()), nil
			}
			if t == nil {
				return actool.Errorf("no enabled PoC with key " + a.Key + " (use find_poc to list the library)"), nil
			}
			params := a.Params
			if params == nil {
				params = map[string]any{}
			}
			switch t.Kind {
			case "command":
				return s.runCommandTool(ctx, t.Key, t.Exec, params, tc)
			case "script":
				return s.runScriptTool(ctx, t.Key, t.Exec, params, tc)
			case "http":
				return s.runHTTPTool(ctx, t.Key, t.Exec, params, tc)
			default:
				return actool.Errorf("PoC " + t.Key + " has non-executable kind " + t.Kind + "; use get_poc to read it"), nil
			}
		},
	})
}
