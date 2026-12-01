package mailbox

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDigestExtractsLinksAndCodes(t *testing.T) {
	var m Message
	body := "Welcome! Confirm here: https://target.example/verify?token=abc123DEF .\nYour code is 482913. Ref 12."
	digest(&m, body)

	if len(m.Links) != 1 || m.Links[0] != "https://target.example/verify?token=abc123DEF" {
		t.Fatalf("links = %v, want the verify URL without trailing period", m.Links)
	}
	// 482913 is a 6-digit OTP; "12" and "123" are too short / glued and must not appear as the OTP.
	if !contains(m.Codes, "482913") {
		t.Fatalf("codes = %v, want 482913", m.Codes)
	}
	for _, c := range m.Codes {
		if c == "12" {
			t.Fatalf("codes = %v, 2-digit 12 should not be captured", m.Codes)
		}
	}
}

func TestDedupe(t *testing.T) {
	got := dedupe([]string{"a", "a", " b ", "", "b"})
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("dedupe = %v", got)
	}
}

func TestCreateOwnedUnconfigured(t *testing.T) {
	cfg := Config{DisableDisposable: true} // no IMAP either
	if _, err := Create(context.Background(), cfg, "auto"); err == nil {
		t.Fatal("auto with no backend should error")
	}
	if _, err := Create(context.Background(), cfg, "owned"); err == nil {
		t.Fatal("owned with no IMAP should error")
	}
}

func TestCreateOwnedAddress(t *testing.T) {
	cfg := Config{IMAPHost: "imap.example", IMAPUsername: "catch@example", IMAPPassword: "pw", MailDomain: "example.com"}
	h, err := Create(context.Background(), cfg, "owned")
	if err != nil {
		t.Fatal(err)
	}
	if h.Provider != ProviderIMAP || !strings.HasSuffix(h.Address, "@example.com") {
		t.Fatalf("owned handle = %+v", h)
	}
}

// mockMailTM stands in for the mail.tm REST API.
func mockMailTM(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/domains", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]any{{"domain": "mock.test", "isActive": true}})
	})
	mux.HandleFunc("/accounts", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"id": "acc1", "address": "x@mock.test"})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"token": "tok-123", "id": "acc1"})
	})
	mux.HandleFunc("/messages/msg1", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-123" {
			w.WriteHeader(401)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"text": "Verify: https://target.example/v?c=xyz code 654321",
		})
	})
	mux.HandleFunc("/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-123" {
			w.WriteHeader(401)
			return
		}
		// Hydra-style collection to exercise unmarshalMaybeHydra.
		json.NewEncoder(w).Encode(map[string]any{
			"hydra:member": []map[string]any{
				{"id": "msg1", "subject": "Confirm your account", "from": map[string]any{"address": "no-reply@target.example"}},
			},
		})
	})
	return httptest.NewServer(mux)
}

func TestDisposableRoundTrip(t *testing.T) {
	srv := mockMailTM(t)
	defer srv.Close()
	cfg := Config{DisposableBaseURL: srv.URL}

	h, err := Create(context.Background(), cfg, "disposable")
	if err != nil {
		t.Fatal(err)
	}
	if h.Provider != ProviderDisposable || !strings.HasSuffix(h.Address, "@mock.test") {
		t.Fatalf("handle = %+v", h)
	}

	msgs, err := Poll(context.Background(), cfg, h)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].Subject != "Confirm your account" {
		t.Fatalf("subject = %q", msgs[0].Subject)
	}
	if !contains(msgs[0].Links, "https://target.example/v?c=xyz") {
		t.Fatalf("links = %v", msgs[0].Links)
	}
	if !contains(msgs[0].Codes, "654321") {
		t.Fatalf("codes = %v", msgs[0].Codes)
	}
}

func TestParseRFC822MultipartQP(t *testing.T) {
	raw := "From: no-reply@target.example\r\n" +
		"Subject: =?utf-8?q?Confirm?=\r\n" +
		"Content-Type: multipart/alternative; boundary=BOUND\r\n" +
		"\r\n" +
		"--BOUND\r\n" +
		"Content-Type: text/plain\r\n" +
		"Content-Transfer-Encoding: quoted-printable\r\n" +
		"\r\n" +
		"Click https://target.example/confirm?id=3D9 now. Code 135790.\r\n" +
		"--BOUND--\r\n"
	m := parseRFC822([]byte(raw))
	if m.Subject != "Confirm" {
		t.Fatalf("subject = %q", m.Subject)
	}
	// =3D decodes to '=', so the URL must come through intact.
	if !contains(m.Links, "https://target.example/confirm?id=9") {
		t.Fatalf("links = %v (QP decode failed?)", m.Links)
	}
	if !contains(m.Codes, "135790") {
		t.Fatalf("codes = %v", m.Codes)
	}
}

func TestLiteralSizeAndSearch(t *testing.T) {
	if n, ok := literalSize("* 1 FETCH (BODY[] {42}"); !ok || n != 42 {
		t.Fatalf("literalSize = %d,%v", n, ok)
	}
	if _, ok := literalSize("a1 OK done"); ok {
		t.Fatal("non-literal line matched")
	}
	uids := parseSearch([]string{"* SEARCH 3 7 11", "a1 OK"})
	if len(uids) != 3 || uids[2] != "11" {
		t.Fatalf("parseSearch = %v", uids)
	}
}

func contains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}
