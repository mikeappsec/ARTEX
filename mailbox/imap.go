package mailbox

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Owned backend: a catch-all domain the operator controls, read over IMAP. The
// agent gets <random>@MailDomain; mail sent there is delivered to the catch-all
// mailbox (IMAPUsername) and read with SEARCH TO "<addr>".
//
// A deliberately small IMAP client (LOGIN / SELECT / UID SEARCH / UID FETCH) over
// TLS — enough to read verification mail, without pulling in a dependency. Message
// bodies are decoded with the standard library (net/mail + mime/*).

func createIMAP(cfg Config) (Handle, error) {
	// No network call needed: the address is just a fresh local part under the
	// catch-all domain. Verify reachability lazily on the first Poll.
	address := randomLocalPart() + "@" + strings.TrimSpace(cfg.MailDomain)
	return Handle{Address: address, Provider: ProviderIMAP}, nil
}

func pollIMAP(cfg Config, h Handle) ([]Message, error) {
	if !cfg.IMAPConfigured() {
		return nil, ErrNoBackend{Kind: ProviderIMAP}
	}
	port := cfg.IMAPPort
	if port == 0 {
		port = 993
	}
	addr := net.JoinHostPort(strings.TrimSpace(cfg.IMAPHost), strconv.Itoa(port))

	d := &net.Dialer{Timeout: 15 * time.Second}
	conn, err := tls.DialWithDialer(d, "tcp", addr, &tls.Config{ServerName: strings.TrimSpace(cfg.IMAPHost)})
	if err != nil {
		return nil, fmt.Errorf("imap dial %s: %w", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))

	c := &imapConn{conn: conn, r: bufio.NewReader(conn)}
	if _, _, err := c.readUntilTag("*greeting*", true); err != nil {
		return nil, fmt.Errorf("imap greeting: %w", err)
	}
	if _, _, err := c.cmd(fmt.Sprintf("LOGIN %s %s", imapQuote(cfg.IMAPUsername), imapQuote(cfg.IMAPPassword))); err != nil {
		return nil, fmt.Errorf("imap login: %w", err)
	}
	defer c.cmd("LOGOUT")
	if _, _, err := c.cmd("SELECT INBOX"); err != nil {
		return nil, fmt.Errorf("imap select: %w", err)
	}

	lines, _, err := c.cmd(fmt.Sprintf(`UID SEARCH TO %s`, imapQuote(h.Address)))
	if err != nil {
		return nil, fmt.Errorf("imap search: %w", err)
	}
	uids := parseSearch(lines)
	if len(uids) == 0 {
		return nil, nil
	}
	// Newest few only.
	if len(uids) > 10 {
		uids = uids[len(uids)-10:]
	}

	var out []Message
	for _, uid := range uids {
		_, lits, err := c.cmd(fmt.Sprintf("UID FETCH %s (BODY.PEEK[])", uid))
		if err != nil {
			continue
		}
		raw := largest(lits)
		if len(raw) == 0 {
			continue
		}
		m := parseRFC822(raw)
		out = append(out, m)
	}
	sortNewestFirst(out)
	return out, nil
}

// --- minimal IMAP protocol --------------------------------------------------

type imapConn struct {
	conn net.Conn
	r    *bufio.Reader
	tag  int
}

// cmd sends a tagged command and reads the whole response (untagged lines plus any
// literal blocks) until the tagged completion line. A non-OK completion is an error.
func (c *imapConn) cmd(command string) (lines []string, literals [][]byte, err error) {
	c.tag++
	tag := fmt.Sprintf("a%d", c.tag)
	if _, err = fmt.Fprintf(c.conn, "%s %s\r\n", tag, command); err != nil {
		return nil, nil, err
	}
	return c.readUntilTag(tag, false)
}

// readUntilTag reads response lines until one begins with tag+" " (or, for the
// greeting, the first line). Literals ({N}) are read by byte count and returned
// separately; the line that introduced a literal is kept in lines.
func (c *imapConn) readUntilTag(tag string, greeting bool) (lines []string, literals [][]byte, err error) {
	for {
		line, err := c.r.ReadString('\n')
		if err != nil {
			return lines, literals, err
		}
		trimmed := strings.TrimRight(line, "\r\n")

		// Literal? {N} at end of line → read N raw bytes next.
		if n, ok := literalSize(trimmed); ok {
			buf := make([]byte, n)
			if _, err := io.ReadFull(c.r, buf); err != nil {
				return lines, literals, err
			}
			literals = append(literals, buf)
			lines = append(lines, trimmed)
			continue
		}

		lines = append(lines, trimmed)

		if greeting {
			if strings.HasPrefix(trimmed, "* OK") || strings.HasPrefix(trimmed, "* PREAUTH") {
				return lines, literals, nil
			}
			if strings.HasPrefix(trimmed, "* BYE") || strings.HasPrefix(trimmed, "* NO") {
				return lines, literals, fmt.Errorf("server refused: %s", trimmed)
			}
			continue
		}
		if strings.HasPrefix(trimmed, tag+" ") {
			rest := strings.TrimPrefix(trimmed, tag+" ")
			if strings.HasPrefix(rest, "OK") {
				return lines, literals, nil
			}
			return lines, literals, fmt.Errorf("%s", rest)
		}
	}
}

var literalRe = regexp.MustCompile(`\{(\d+)\}$`)

func literalSize(line string) (int, bool) {
	m := literalRe.FindStringSubmatch(line)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	return n, true
}

func parseSearch(lines []string) []string {
	for _, l := range lines {
		if strings.HasPrefix(l, "* SEARCH") {
			fields := strings.Fields(strings.TrimPrefix(l, "* SEARCH"))
			return fields
		}
	}
	return nil
}

func largest(lits [][]byte) []byte {
	var best []byte
	for _, l := range lits {
		if len(l) > len(best) {
			best = l
		}
	}
	return best
}

// imapQuote wraps a string as an IMAP quoted string, escaping " and \.
func imapQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

// --- message decoding (stdlib) ----------------------------------------------

func parseRFC822(raw []byte) Message {
	m := Message{ReceivedAt: time.Now()}
	msg, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		// Not a parseable message — still try to pull links/codes from the raw bytes.
		digest(&m, string(raw))
		return m
	}
	dec := &mime.WordDecoder{}
	if s, e := dec.DecodeHeader(msg.Header.Get("Subject")); e == nil {
		m.Subject = s
	} else {
		m.Subject = msg.Header.Get("Subject")
	}
	m.From = msg.Header.Get("From")
	if t, e := mail.ParseDate(msg.Header.Get("Date")); e == nil {
		m.ReceivedAt = t
	}
	body := decodePart(msg.Header.Get("Content-Type"), msg.Header.Get("Content-Transfer-Encoding"), msg.Body)
	digest(&m, body)
	return m
}

// decodePart returns the decoded text of a MIME part, walking into multipart
// bodies and concatenating text/plain + text/html parts.
func decodePart(contentType, transferEnc string, body io.Reader) string {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = "text/plain"
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			raw, _ := io.ReadAll(io.LimitReader(body, 1<<20))
			return string(raw)
		}
		mr := multipart.NewReader(body, boundary)
		var sb strings.Builder
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			sb.WriteString(decodePart(p.Header.Get("Content-Type"), p.Header.Get("Content-Transfer-Encoding"), p))
			sb.WriteString("\n")
		}
		return sb.String()
	}

	var r io.Reader = io.LimitReader(body, 1<<20)
	switch strings.ToLower(strings.TrimSpace(transferEnc)) {
	case "quoted-printable":
		r = quotedprintable.NewReader(r)
	case "base64":
		r = base64.NewDecoder(base64.StdEncoding, newLineStripper(r))
	}
	raw, _ := io.ReadAll(r)
	return string(raw)
}

// newLineStripper drops CR/LF so a wrapped base64 body decodes cleanly.
func newLineStripper(r io.Reader) io.Reader { return &lineStripper{r: r} }

type lineStripper struct {
	r   io.Reader
	buf []byte
}

func (l *lineStripper) Read(p []byte) (int, error) {
	tmp := make([]byte, len(p))
	n, err := l.r.Read(tmp)
	w := 0
	for i := 0; i < n; i++ {
		if tmp[i] == '\r' || tmp[i] == '\n' {
			continue
		}
		p[w] = tmp[i]
		w++
	}
	return w, err
}
