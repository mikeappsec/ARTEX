package db

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestPoCLibrary round-trips a PoC custom tool through the shared-library queries:
// it is found by CVE / product / tag, its sealed exec comes back decrypted, and a
// non-PoC or disabled tool is excluded.
func TestPoCLibrary(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	const key = "test_poc_log4shell"
	const nonPoC = "test_nonpoc_tool"
	_ = d.DeleteCustomTool(key)
	_ = d.DeleteCustomTool(nonPoC)
	t.Cleanup(func() { _ = d.DeleteCustomTool(key); _ = d.DeleteCustomTool(nonPoC) })

	code := `{"code":"import sys,json\nprint('probe', json.load(sys.stdin))"}`
	if err := d.CreateCustomTool(&Tool{
		Key: key, Description: "Log4Shell JNDI probe", Kind: "script", Exec: json.RawMessage(code), Enabled: true,
		IsPoc: true, CVE: "CVE-2021-44228", Product: "Apache Log4j < 2.15",
		Tags: []string{"rce", "jndi", "supply-chain"},
		Refs: []string{"https://nvd.nist.gov/vuln/detail/CVE-2021-44228"},
	}); err != nil {
		t.Fatalf("create poc: %v", err)
	}
	// A plain custom tool (not a PoC) must never appear in the library.
	if err := d.CreateCustomTool(&Tool{
		Key: nonPoC, Description: "plain", Kind: "command", Exec: json.RawMessage(`{"command":"id"}`), Enabled: true,
	}); err != nil {
		t.Fatalf("create non-poc: %v", err)
	}

	hasKey := func(list []*Tool) bool {
		for _, x := range list {
			if x.Key == key {
				return true
			}
		}
		return false
	}
	for _, q := range []string{"CVE-2021-44228", "log4j", "jndi", "cve-2021", ""} {
		got, err := d.ListPoCs(q)
		if err != nil {
			t.Fatalf("ListPoCs(%q): %v", q, err)
		}
		if !hasKey(got) {
			t.Errorf("ListPoCs(%q) did not find the PoC", q)
		}
		for _, x := range got {
			if x.Key == nonPoC {
				t.Errorf("ListPoCs(%q) returned a non-PoC tool", q)
			}
		}
	}
	// A query that matches nothing returns the PoC? No — must exclude it.
	if got, _ := d.ListPoCs("heartbleed-openssl"); hasKey(got) {
		t.Error("ListPoCs matched an unrelated query")
	}

	// GetPoC returns it with metadata + decrypted exec; a non-PoC returns nil.
	p, err := d.GetPoC(key)
	if err != nil || p == nil {
		t.Fatalf("GetPoC: %v / %v", p, err)
	}
	if p.CVE != "CVE-2021-44228" || len(p.Tags) != 3 || len(p.Refs) != 1 {
		t.Errorf("metadata lost: cve=%q tags=%v refs=%v", p.CVE, p.Tags, p.Refs)
	}
	if !strings.Contains(string(p.Exec), "json.load(sys.stdin)") {
		t.Errorf("exec not decrypted on read: %s", p.Exec)
	}
	if np, _ := d.GetPoC(nonPoC); np != nil {
		t.Error("GetPoC returned a non-PoC tool")
	}

	// A disabled PoC is excluded from both find and get.
	p.Enabled = false
	if err := d.UpdateCustomTool(p); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if got, _ := d.ListPoCs("log4j"); hasKey(got) {
		t.Error("disabled PoC still listed")
	}
	if dp, _ := d.GetPoC(key); dp != nil {
		t.Error("disabled PoC still fetched")
	}
}
