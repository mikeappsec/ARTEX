package mailbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// Disposable backend: mail.tm (https://docs.mail.tm). No API key. Flow:
//   GET  /domains            → an active domain to register under
//   POST /accounts           → create <random>@<domain> with a random password
//   POST /token              → bearer token for that account
//   GET  /messages           → inbox list (needs the token)
//   GET  /messages/{id}      → full message (text / html)

type disposableAuth struct {
	Token    string `json:"token"`
	Password string `json:"password"`
}

func createDisposable(ctx context.Context, cfg Config) (Handle, error) {
	base := cfg.disposableBase()

	domain, err := mailtmDomain(ctx, base)
	if err != nil {
		return Handle{}, fmt.Errorf("mail.tm: pick domain: %w", err)
	}
	address := randomLocalPart() + "@" + domain
	password := randomPassword()

	// Create the account (201). A 422 means the address collided — unlikely with a
	// random local part, but surface it clearly rather than looping forever.
	if _, err := mailtmJSON(ctx, http.MethodPost, base+"/accounts", "", map[string]string{
		"address": address, "password": password,
	}); err != nil {
		return Handle{}, fmt.Errorf("mail.tm: create account: %w", err)
	}

	var tok struct {
		Token string `json:"token"`
	}
	body, err := mailtmJSON(ctx, http.MethodPost, base+"/token", "", map[string]string{
		"address": address, "password": password,
	})
	if err != nil {
		return Handle{}, fmt.Errorf("mail.tm: get token: %w", err)
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.Token == "" {
		return Handle{}, fmt.Errorf("mail.tm: token response had no token")
	}

	auth, _ := json.Marshal(disposableAuth{Token: tok.Token, Password: password})
	return Handle{Address: address, Provider: ProviderDisposable, Auth: auth}, nil
}

func pollDisposable(ctx context.Context, cfg Config, h Handle) ([]Message, error) {
	base := cfg.disposableBase()
	var a disposableAuth
	if err := json.Unmarshal(h.Auth, &a); err != nil || a.Token == "" {
		return nil, fmt.Errorf("mailbox handle is missing its mail.tm token (was it created with this backend?)")
	}

	body, err := mailtmJSON(ctx, http.MethodGet, base+"/messages", a.Token, nil)
	if err != nil {
		return nil, fmt.Errorf("mail.tm: list messages: %w", err)
	}
	// The API returns either a bare array or a Hydra collection {"hydra:member":[...]}.
	var list []struct {
		ID      string `json:"id"`
		Subject string `json:"subject"`
		From    struct {
			Address string `json:"address"`
		} `json:"from"`
		CreatedAt time.Time `json:"createdAt"`
	}
	if !unmarshalMaybeHydra(body, &list) {
		return nil, fmt.Errorf("mail.tm: unexpected messages payload")
	}

	out := make([]Message, 0, len(list))
	for _, it := range list {
		m := Message{From: it.From.Address, Subject: it.Subject, ReceivedAt: it.CreatedAt}
		// Fetch the full body for link/code extraction; fall back to the summary.
		full, err := mailtmJSON(ctx, http.MethodGet, base+"/messages/"+it.ID, a.Token, nil)
		var bodyText string
		if err == nil {
			var detail struct {
				Text  string   `json:"text"`
				HTML  []string `json:"html"`
				Intro string   `json:"intro"`
			}
			if json.Unmarshal(full, &detail) == nil {
				bodyText = detail.Text
				if len(detail.HTML) > 0 {
					bodyText += "\n" + strings.Join(detail.HTML, "\n")
				}
				if bodyText == "" {
					bodyText = detail.Intro
				}
			}
		}
		digest(&m, bodyText)
		out = append(out, m)
	}
	sortNewestFirst(out)
	return out, nil
}

func mailtmDomain(ctx context.Context, base string) (string, error) {
	body, err := mailtmJSON(ctx, http.MethodGet, base+"/domains", "", nil)
	if err != nil {
		return "", err
	}
	var domains []struct {
		Domain   string `json:"domain"`
		IsActive bool   `json:"isActive"`
	}
	if !unmarshalMaybeHydra(body, &domains) {
		return "", fmt.Errorf("unexpected domains payload")
	}
	for _, d := range domains {
		if d.IsActive && d.Domain != "" {
			return d.Domain, nil
		}
	}
	for _, d := range domains {
		if d.Domain != "" {
			return d.Domain, nil
		}
	}
	return "", fmt.Errorf("no domains available")
}

// unmarshalMaybeHydra unmarshals either a bare JSON array or a Hydra collection
// ({"hydra:member":[...]}) into v (a pointer to a slice). Returns false on failure.
func unmarshalMaybeHydra(body []byte, v any) bool {
	if json.Unmarshal(body, v) == nil {
		return true
	}
	var wrap struct {
		Member json.RawMessage `json:"hydra:member"`
	}
	if json.Unmarshal(body, &wrap) == nil && len(wrap.Member) > 0 {
		return json.Unmarshal(wrap.Member, v) == nil
	}
	return false
}

func mailtmJSON(ctx context.Context, method, url, token string, payload any) ([]byte, error) {
	var rdr io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, clip(string(body), 200))
	}
	return body, nil
}

const localAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

func randomLocalPart() string {
	// Lead with a letter (some providers reject a leading digit); 14 chars total.
	b := make([]byte, 14)
	b[0] = localAlphabet[randInt(26)]
	for i := 1; i < len(b); i++ {
		b[i] = localAlphabet[randInt(len(localAlphabet))]
	}
	return string(b)
}

func randomPassword() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789!@#$%"
	b := make([]byte, 20)
	for i := range b {
		b[i] = alphabet[randInt(len(alphabet))]
	}
	return string(b)
}

func randInt(n int) int {
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(v.Int64())
}
