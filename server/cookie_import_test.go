package server

import (
	"strings"
	"testing"
)

// A trimmed copy of a real Chrome DevTools cookie export (tab-separated), including
// the truncated first line (its Name scrolled off the top of the paste), a JWT
// auth cookie, Akamai bot-manager cookies, and three distinct cookie domains.
const sampleCookieTable = "" +
	"41504892C03445E4~-1~YAAQ~-1~-1\t.bybit.com\t/\t2027-11-19T19:45:38.714Z\t564\t\t✓\t\t\t\tMedium\n" +
	"_by_l_g_d\tca9af5f3-c85d-c918\t.testnet.bybit.com\t/\t2027-03-19T19:47:07.000Z\t45\t\t\t\t\t\tMedium\n" +
	"_fwb\t233UgfXAg0j39hskgmJGNIF\t.testnet.bybit.com\t/\t2027-12-24T04:11:33.827Z\t41\t\t\t\t\t\tMedium\n" +
	"ak_bmsc\t4FC77136FB0C822B\t.bybit.com\t/\t2026-11-19T21:45:37.714Z\t471\t✓\t\t\t\t\tMedium\n" +
	"bm_sz\t466FF276311E97CE\t.bybit.com\t/\t2026-11-19T23:45:37.511Z\t466\t\t\t\t\t\tMedium\n" +
	"isLogin-testnet\t1\t.bybit.com\t/\t2027-01-18T19:47:06.598Z\t16\t\t✓\tLax\t\t\tMedium\n" +
	// secure-token-testnet: a real JWT whose payload is {"user_id":107211768,"exp":1795248611}
	"secure-token-testnet\teyJhbGciOiJFUzI1NiJ9.eyJ1c2VyX2lkIjoxMDcyMTE3NjgsImV4cCI6MTc5NTI0ODYxMX0.sig\t.bybit.com\t/\t2026-11-21T08:10:11.392Z\t423\t✓\t✓\tLax\t\t\tMedium\n" +
	"by_token_print\tf12b16bd4at0ztoy\ttestnet.bybit.com\t/\tSession\t47\t\t\t\t\t\tMedium\n" +
	"Name\tValue\tDomain\tPath\tExpires\tSize\tHttpOnly\tSecure\tSameSite\t\tPriority\n" + // header row must be skipped
	"\n"

func TestParseCookieTable(t *testing.T) {
	cookies, skipped := parseCookieTable(sampleCookieTable)
	if len(cookies) != 7 {
		t.Fatalf("want 7 usable cookies, got %d: %+v", len(cookies), cookies)
	}
	// The truncated first line (domain column = "/") and the header row are skipped.
	if len(skipped) != 2 {
		t.Fatalf("want 2 skipped lines, got %d: %v", len(skipped), skipped)
	}
	// The header row rejection must be reported.
	joined := strings.Join(skipped, " | ")
	if !strings.Contains(joined, "header row or truncated") {
		t.Errorf("skip reasons missing the truncated/header case: %v", skipped)
	}
}

func TestBuildCookieJars(t *testing.T) {
	cookies, _ := parseCookieTable(sampleCookieTable)
	jars := buildCookieJars(cookies)
	if len(jars) != 3 {
		t.Fatalf("want 3 domain jars (.bybit.com, .testnet.bybit.com, testnet.bybit.com), got %d", len(jars))
	}
	byDomain := map[string]string{}
	for _, j := range jars {
		byDomain[j.Domain] = j.Password
		if j.Username != "browser-session:107211768" {
			t.Errorf("jar %s: username = %q, want the JWT-derived session id", j.Domain, j.Username)
		}
		if j.Source != "user" {
			t.Errorf("jar %s: source = %q, want user", j.Domain, j.Source)
		}
	}
	// The .bybit.com jar must be a ready-to-send Cookie header carrying BOTH the
	// auth cookie and the Akamai bot-manager cookies, joined with "; ".
	jar := byDomain[".bybit.com"]
	for _, want := range []string{"secure-token-testnet=eyJ", "isLogin-testnet=1", "ak_bmsc=4FC77136FB0C822B", "bm_sz="} {
		if !strings.Contains(jar, want) {
			t.Errorf(".bybit.com jar missing %q:\n%s", want, jar)
		}
	}
	if strings.Count(jar, "; ") != 3 { // 4 cookies -> 3 separators
		t.Errorf(".bybit.com jar should join 4 cookies with 3 separators, got %d:\n%s", strings.Count(jar, "; "), jar)
	}
	// testnet.bybit.com (host-only) must be its own jar, separate from .bybit.com.
	if !strings.Contains(byDomain["testnet.bybit.com"], "by_token_print=") {
		t.Errorf("host-only testnet.bybit.com jar wrong: %q", byDomain["testnet.bybit.com"])
	}
}

func TestDeriveSession(t *testing.T) {
	cookies, _ := parseCookieTable(sampleCookieTable)
	uid, exp := deriveSession(cookies)
	if uid != "107211768" {
		t.Errorf("uid = %q, want 107211768 (from the JWT user_id, no float exponent)", uid)
	}
	if exp == "" || !strings.HasPrefix(exp, "2026-11-2") {
		t.Errorf("exp = %q, want the JWT expiry in UTC", exp)
	}
	// The jar note must surface the expiry so the operator knows when to re-capture.
	jars := buildCookieJars(cookies)
	if !strings.Contains(jars[0].Note, "Session token expires") {
		t.Errorf("note missing session expiry: %q", jars[0].Note)
	}
}
