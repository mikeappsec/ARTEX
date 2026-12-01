package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestPocSummaryAndBody(t *testing.T) {
	script := &db.Tool{
		Key: "log4shell", Kind: "script", Description: "JNDI probe",
		Exec:    json.RawMessage(`{"code":"print('x')","timeout_ms":5000}`),
		IsPoc:   true,
		CVE:     "CVE-2021-44228",
		Product: "Apache Log4j < 2.15",
		Tags:    []string{"rce", "jndi"},
		Refs:    []string{"https://nvd.nist.gov/vuln/detail/CVE-2021-44228"},
	}
	sum := pocSummary(script)
	if sum["cve"] != "CVE-2021-44228" || sum["key"] != "log4shell" {
		t.Fatalf("summary wrong: %+v", sum)
	}
	// the script body is NOT part of the summary (find_poc stays lightweight)
	if _, ok := sum["body"]; ok {
		t.Error("summary must not carry the script body")
	}
	body, how := pocBody(script)
	if body != "print('x')" {
		t.Errorf("script body = %q", body)
	}
	if !strings.Contains(how, "Python") {
		t.Errorf("how_to_run = %q", how)
	}

	cmd := &db.Tool{Key: "x", Kind: "command", Exec: json.RawMessage(`{"command":"curl {target}"}`)}
	if b, _ := pocBody(cmd); b != "curl {target}" {
		t.Errorf("command body = %q", b)
	}

	// empty metadata fields are omitted from the summary (no noise)
	bare := &db.Tool{Key: "y", Kind: "command"}
	s := pocSummary(bare)
	for _, k := range []string{"cve", "product", "tags", "refs"} {
		if _, ok := s[k]; ok {
			t.Errorf("empty %q should be omitted from summary", k)
		}
	}
}
