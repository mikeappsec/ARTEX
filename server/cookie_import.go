package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

// Bulk cookie import. The operator pastes a browser cookie export — the Chrome
// DevTools "Application > Cookies" table, which is tab-separated:
//
//	Name <TAB> Value <TAB> Domain <TAB> Path <TAB> Expires <TAB> Size <TAB>
//	HttpOnly <TAB> Secure <TAB> SameSite <TAB> ... <TAB> Priority
//
// and ARTEX turns each cookie Domain into ONE task credential whose password is
// the ready-to-send `Cookie:` header for that domain (all that domain's cookies
// joined as "name=value; name=value"). The agent then replays the authenticated
// session, and the CDN / bot-manager cookies (Akamai ak_bmsc / bm_sz, etc.) ride
// along in the same header so it is not WAF-blocked. These are the operator's OWN
// session cookies, for authorized in-scope testing.

// parsedCookie is one usable cookie parsed from the pasted table.
type parsedCookie struct {
	Name   string
	Value  string
	Domain string
}

// hostRe recognises a cookie Domain attribute (optionally leading-dot). It is
// what separates a real cookie line from a header row ("Domain") or a line whose
// Name scrolled off the top of the paste (Domain column then holds "/" or a value).
var hostRe = regexp.MustCompile(`^\.?([a-zA-Z0-9][a-zA-Z0-9-]*\.)+[a-zA-Z]{2,}$`)

// jwtRe matches a three-segment base64url JWT, used to pull the session identity
// (user id + expiry) out of an auth cookie for the credential note.
var jwtRe = regexp.MustCompile(`^[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]+$`)

// parseCookieTable parses a pasted DevTools cookie table tolerantly. Lines are
// split on TAB; a line is kept only when it has a non-empty Name, a Value, and a
// Domain column that looks like a host (which rejects the header row and any
// truncated line). Each rejected non-empty line yields a short skip reason so the
// operator can see what was dropped.
func parseCookieTable(raw string) (cookies []parsedCookie, skipped []string) {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) < 3 {
			skipped = append(skipped, skipReason(line, "not tab-separated (need Name, Value, Domain columns)"))
			continue
		}
		name := strings.TrimSpace(cols[0])
		value := strings.TrimSpace(cols[1])
		domain := strings.TrimSpace(cols[2])
		switch {
		case name == "" || strings.ContainsAny(name, " \t"):
			skipped = append(skipped, skipReason(line, "no usable cookie name"))
		case !hostRe.MatchString(domain):
			// Header row, or a line whose Name was cut off so columns are shifted.
			skipped = append(skipped, skipReason(line, "domain column is not a host (header row or truncated line?)"))
		case value == "":
			skipped = append(skipped, skipReason(line, "empty value"))
		default:
			cookies = append(cookies, parsedCookie{Name: name, Value: value, Domain: domain})
		}
	}
	return cookies, skipped
}

// buildCookieJars groups cookies by Domain (preserving first-seen order) and
// builds one credential per domain whose password is that domain's Cookie header.
func buildCookieJars(cookies []parsedCookie) []db.TaskCredentialInput {
	order := []string{}
	byDomain := map[string][]parsedCookie{}
	for _, c := range cookies {
		if _, ok := byDomain[c.Domain]; !ok {
			order = append(order, c.Domain)
		}
		byDomain[c.Domain] = append(byDomain[c.Domain], c)
	}
	uid, exp := deriveSession(cookies)
	username := "browser-session"
	if uid != "" {
		username = "browser-session:" + uid
	}

	out := make([]db.TaskCredentialInput, 0, len(order))
	for _, d := range order {
		list := byDomain[d]
		parts := make([]string, 0, len(list))
		names := make([]string, 0, len(list))
		for _, c := range list {
			parts = append(parts, c.Name+"="+c.Value)
			names = append(names, c.Name)
		}
		note := fmt.Sprintf("Browser cookie jar for authenticated testing — send as an HTTP `Cookie:` header on requests to %s. %d cookies: %s. src=browser-export.",
			d, len(list), strings.Join(clipNames(names, 12), ", "))
		if exp != "" {
			note += " Session token expires " + exp + "."
		}
		out = append(out, db.TaskCredentialInput{
			Domain:   d,
			Username: username,
			Password: strings.Join(parts, "; "),
			Source:   "user",
			Note:     note,
		})
	}
	return out
}

// deriveSession scans the cookies for a JWT and returns the session user id and
// expiry (UTC) from its claims, for the credential note. Best-effort: anything
// unparseable is skipped.
func deriveSession(cookies []parsedCookie) (uid, exp string) {
	for _, c := range cookies {
		if !jwtRe.MatchString(c.Value) {
			continue
		}
		segs := strings.Split(c.Value, ".")
		payload, err := base64.RawURLEncoding.DecodeString(segs[1])
		if err != nil {
			continue
		}
		var claims map[string]any
		if json.Unmarshal(payload, &claims) != nil {
			continue
		}
		if uid == "" {
			for _, k := range []string{"user_id", "userId", "uid", "sub"} {
				if v, ok := claims[k]; ok {
					if s := numStr(v); s != "" {
						uid = s
						break
					}
				}
			}
		}
		if exp == "" {
			if v, ok := claims["exp"].(float64); ok && v > 0 {
				exp = time.Unix(int64(v), 0).UTC().Format("2006-01-02 15:04Z")
			}
		}
		if uid != "" && exp != "" {
			break
		}
	}
	return uid, exp
}

// numStr renders a JSON claim value as a plain integer/string, avoiding the
// float exponent form (107211768 not 1.07211768e+08).
func numStr(v any) string {
	switch n := v.(type) {
	case float64:
		if n == float64(int64(n)) {
			return strconv.FormatInt(int64(n), 10)
		}
		return strconv.FormatFloat(n, 'f', -1, 64)
	case string:
		return strings.TrimSpace(n)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func clipNames(names []string, max int) []string {
	if len(names) <= max {
		return names
	}
	out := append([]string{}, names[:max]...)
	return append(out, fmt.Sprintf("…(+%d more)", len(names)-max))
}

func skipReason(line, why string) string {
	l := strings.TrimSpace(line)
	if len(l) > 60 {
		l = l[:60] + "…"
	}
	return l + " — " + why
}

type importCookiesReq struct {
	Cookies string `json:"cookies"`
}

// importTaskCredentials bulk-imports a pasted browser cookie table into this
// task's credentials, one jar credential per cookie domain. Re-importing the same
// session overwrites in place (stable domain + username), so it stays idempotent.
func (s *Server) importTaskCredentials(w http.ResponseWriter, r *http.Request) {
	id, ok := s.taskCredentialTaskID(w, r)
	if !ok {
		return
	}
	var req importCookiesReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Cookies) == "" {
		writeErr(w, 400, "no cookies pasted")
		return
	}
	cookies, skipped := parseCookieTable(req.Cookies)
	if len(cookies) == 0 {
		writeErr(w, 400, "no usable cookies found — paste the Chrome DevTools cookie table (Application > Cookies, select rows, copy)")
		return
	}
	jars := buildCookieJars(cookies)
	created := make([]map[string]any, 0, len(jars))
	for _, in := range jars {
		c, err := s.m.PG().UpsertTaskCredential(id, in)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		created = append(created, taskCredentialDTO(c))
	}
	writeJSON(w, 201, map[string]any{
		"created": created,
		"domains": len(jars),
		"cookies": len(cookies),
		"skipped": skipped,
	})
}
