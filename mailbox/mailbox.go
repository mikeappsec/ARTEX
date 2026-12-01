// Package mailbox gives the agent a throwaway inbox so it can complete a target's
// account-registration flow end-to-end (receive the confirmation link / OTP)
// without a human supplying credentials.
//
// Two backends, layered (see Create's "auto" kind):
//   - disposable: a public temp-mail API (mail.tm), zero config, the default.
//   - owned (imap): a catch-all domain the operator controls, read over IMAP.
//     Not on disposable-email blocklists, so it works where the target rejects
//     mail.tm's domains.
//
// Everything here runs in the backend process, NOT as agent shell commands: the
// worker's own HTTP egress is gated to the in-scope target, so an agent `curl` to
// the mail service would be blocked. Making the calls here sidesteps that gate.
// Only random throwaway inboxes are created — no operator/user address is ever
// sent to the mail service.
package mailbox

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Config is the mailbox backend configuration, loaded from app settings.
type Config struct {
	// DisableDisposable turns the mail.tm backend off (owned-only deployments).
	DisableDisposable bool
	// DisposableBaseURL overrides the temp-mail API base (default https://api.mail.tm).
	DisposableBaseURL string
	// Owned/IMAP catch-all backend.
	IMAPHost     string
	IMAPPort     int
	IMAPUsername string
	IMAPPassword string
	MailDomain   string // catch-all domain; owned addresses are <random>@MailDomain
}

func (c Config) disposableEnabled() bool { return !c.DisableDisposable }

// IMAPConfigured reports whether the owned backend has everything it needs.
func (c Config) IMAPConfigured() bool {
	return strings.TrimSpace(c.IMAPHost) != "" &&
		strings.TrimSpace(c.IMAPUsername) != "" &&
		c.IMAPPassword != "" &&
		strings.TrimSpace(c.MailDomain) != ""
}

func (c Config) disposableBase() string {
	if b := strings.TrimRight(strings.TrimSpace(c.DisposableBaseURL), "/"); b != "" {
		return b
	}
	return "https://api.mail.tm"
}

// Provider names, also persisted in a Handle and in the DB.
const (
	ProviderDisposable = "disposable"
	ProviderIMAP       = "imap"
)

// Handle identifies a created mailbox and carries the per-provider state needed to
// read it later (so it survives a worker/context roll-over when persisted). For the
// disposable backend Auth holds the API token + account id; for IMAP it is empty
// (the address plus the shared IMAP credentials are enough).
type Handle struct {
	Address  string          `json:"address"`
	Provider string          `json:"provider"`
	Auth     json.RawMessage `json:"auth,omitempty"`
}

// Message is one received email, pre-digested: Links and Codes are extracted from
// the body so the agent can act on a verification mail without re-parsing it.
type Message struct {
	From       string    `json:"from"`
	Subject    string    `json:"subject"`
	Text       string    `json:"text,omitempty"`
	Links      []string  `json:"links,omitempty"`
	Codes      []string  `json:"codes,omitempty"`
	ReceivedAt time.Time `json:"received_at"`
}

// ErrNoBackend is returned when the requested kind has no configured backend.
type ErrNoBackend struct{ Kind string }

func (e ErrNoBackend) Error() string {
	switch e.Kind {
	case ProviderIMAP:
		return "owned mailbox requested but IMAP is not configured (set mailbox_imap_* and mailbox_domain in settings)"
	default:
		return "no mailbox backend available: disposable is disabled and IMAP is not configured"
	}
}

var httpClient = &http.Client{Timeout: 20 * time.Second}

// Create provisions a mailbox. kind is one of:
//   - "auto" (or ""): disposable when enabled, otherwise owned/IMAP.
//   - "disposable": force the temp-mail backend.
//   - "owned": force the operator catch-all over IMAP.
func Create(ctx context.Context, cfg Config, kind string) (Handle, error) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case ProviderIMAP, "owned":
		if !cfg.IMAPConfigured() {
			return Handle{}, ErrNoBackend{Kind: ProviderIMAP}
		}
		return createIMAP(cfg)
	case ProviderDisposable:
		if !cfg.disposableEnabled() {
			return Handle{}, ErrNoBackend{Kind: ProviderDisposable}
		}
		return createDisposable(ctx, cfg)
	case "", "auto":
		if cfg.disposableEnabled() {
			return createDisposable(ctx, cfg)
		}
		if cfg.IMAPConfigured() {
			return createIMAP(cfg)
		}
		return Handle{}, ErrNoBackend{Kind: "auto"}
	default:
		return Handle{}, fmt.Errorf("unknown mailbox kind %q (use auto, disposable, or owned)", kind)
	}
}

// Poll fetches the messages currently in the mailbox, newest first.
func Poll(ctx context.Context, cfg Config, h Handle) ([]Message, error) {
	switch h.Provider {
	case ProviderDisposable:
		return pollDisposable(ctx, cfg, h)
	case ProviderIMAP:
		return pollIMAP(cfg, h)
	default:
		return nil, fmt.Errorf("unknown mailbox provider %q", h.Provider)
	}
}

// --- body extraction --------------------------------------------------------

var (
	linkRe = regexp.MustCompile(`https?://[^\s"'<>)\]}]+`)
	// A standalone 4–8 digit run (common OTP length), not glued to other digits.
	codeRe = regexp.MustCompile(`\b\d{4,8}\b`)
)

// digest fills Links and Codes from a message body (plain text and/or decoded HTML).
func digest(m *Message, body string) {
	m.Links = dedupe(linkRe.FindAllString(body, -1))
	// Trim trailing punctuation that regexes commonly over-capture from prose.
	for i, l := range m.Links {
		m.Links[i] = strings.TrimRight(l, ".,;")
	}
	m.Codes = dedupe(codeRe.FindAllString(body, -1))
	if m.Text == "" {
		m.Text = clip(body, 4000)
	}
}

func dedupe(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…(truncated)"
}

func sortNewestFirst(ms []Message) {
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].ReceivedAt.After(ms[j].ReceivedAt) })
}
