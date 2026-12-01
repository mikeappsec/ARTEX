package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// save_browser_session bridges a browser-driven login (e.g. playwright-cli, which
// gets past anti-bot flows that curl trips) back into the rest of the framework:
// it turns the post-login cookies into a per-domain `Cookie:` header stored as a
// task credential, exactly like the operator's bulk cookie import, so later
// curl/http requests replay the authenticated session. CDN / bot-manager cookies
// ride along in the same header, so the replayed session is not WAF-blocked.
//
// Typical use (see the playwright-cli skill): after logging in, run
//   playwright-cli --json cookie-list
// and pass its cookies here.

type sessionCookie struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Domain string `json:"domain"`
}

func (t *ToolSet) saveBrowserSession() actool.CoreTool {
	return writeTool(
		"save_browser_session",
		"Persist an authenticated browser session (cookies) so later HTTP/curl requests replay it — the bridge from a browser-driven login (playwright-cli) to authenticated testing. Pass the cookies from `playwright-cli --json cookie-list` (or any list of {name,value,domain}). They are grouped per domain into a ready-to-send `Cookie:` header and stored as task credentials (username 'browser-session'); bot-manager/CDN cookies ride along so the replay is not WAF-blocked. Reuse it via list_task_credentials.\n"+
			"Returns: {saved:[{domain, cookies, credential_id}]}.",
		obj(map[string]any{
			"cookies": map[string]any{
				"type":        "array",
				"description": "cookies to store, each {name, value, domain}. domain may be omitted on an item if the top-level domain is set.",
				"items": obj(map[string]any{
					"name":   str("cookie name"),
					"value":  str("cookie value"),
					"domain": str("cookie domain (e.g. app.example.com); optional if the top-level domain is given"),
				}, "name", "value"),
			},
			"domain":        str("default domain for cookies that omit one (optional)"),
			"username_hint": str("label for the stored credential (optional; default 'browser-session')"),
		}, "cookies"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Cookies      []sessionCookie `json:"cookies"`
				Domain       string          `json:"domain"`
				UsernameHint string          `json:"username_hint"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("invalid input: " + err.Error()), nil
			}
			taskID, bad := t.requireTaskID("save_browser_session")
			if bad != nil {
				return *bad, nil
			}
			if len(a.Cookies) == 0 {
				return actool.Errorf("save_browser_session: no cookies provided"), nil
			}
			username := strings.TrimSpace(a.UsernameHint)
			if username == "" {
				username = "browser-session"
			}
			defDomain := strings.TrimSpace(a.Domain)

			// Group by domain, preserving first-seen order, and drop the leading dot.
			order := []string{}
			byDomain := map[string][]sessionCookie{}
			for _, c := range a.Cookies {
				name := strings.TrimSpace(c.Name)
				if name == "" || c.Value == "" {
					continue
				}
				d := strings.TrimPrefix(strings.TrimSpace(c.Domain), ".")
				if d == "" {
					d = strings.TrimPrefix(defDomain, ".")
				}
				if d == "" {
					continue // no domain to attribute this cookie to
				}
				if _, ok := byDomain[d]; !ok {
					order = append(order, d)
				}
				byDomain[d] = append(byDomain[d], sessionCookie{Name: name, Value: c.Value})
			}
			if len(order) == 0 {
				return actool.Errorf("save_browser_session: no usable cookies (each needs a name, value, and a domain)"), nil
			}

			type saved struct {
				Domain       string `json:"domain"`
				Cookies      int    `json:"cookies"`
				CredentialID int64  `json:"credential_id"`
			}
			out := make([]saved, 0, len(order))
			for _, d := range order {
				list := byDomain[d]
				parts := make([]string, 0, len(list))
				names := make([]string, 0, len(list))
				for _, c := range list {
					parts = append(parts, c.Name+"="+c.Value)
					names = append(names, c.Name)
				}
				note := fmt.Sprintf("Authenticated browser session — send as an HTTP `Cookie:` header on requests to %s. %d cookies: %s. src=browser-login.",
					d, len(list), strings.Join(names, ", "))
				cred, err := t.ts.UpsertTaskCredential(taskID, db.TaskCredentialInput{
					Domain:   d,
					Username: username,
					Password: strings.Join(parts, "; "),
					Source:   "agent",
					Note:     note,
				})
				if err != nil {
					return actool.Errorf("save_browser_session: store failed for " + d + ": " + err.Error()), nil
				}
				out = append(out, saved{Domain: d, Cookies: len(list), CredentialID: cred.ID})
			}
			return jsonResult(map[string]any{"saved": out})
		})
}
