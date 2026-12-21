package smtpcli

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var InsecureMode bool

type Sender struct {
	Host     string
	Port     int
	From     string
	Password string
	// TLSMode selects the encryption. The zero value, TLSAuto, uses STARTTLS
	// when the server offers it.
	TLSMode TLSMode
	// Timeout limits each step: connecting, and every wait for the server.
	// Zero means DefaultTimeout (30 seconds).
	Timeout time.Duration
	auth    Auth
}

type Message struct {
	ContentType string
	From        string
	To          []string
	CC          []string
	BCC         []string
	Subject     string
	Body        string
	Attachments map[string][]byte
}

func NewServer(addr string, port int, from, user, password string) *Sender {
	auth := PlainAuth("", user, password, addr)
	if user == "" && password == "" {
		auth = nil
	}

	return &Sender{
		Host:     addr + ":" + strconv.Itoa(port),
		Port:     port,
		From:     from,
		Password: password,
		auth:     auth}
}

// Send delivers m to everyone in To, CC and BCC.
// BCC addresses never appear in the message itself.
func (s *Sender) Send(m *Message) error {
	rcpts := cleanAddrs(m.To, m.CC, m.BCC)
	if len(rcpts) == 0 {
		return errors.New("smtpcli: message has no recipients")
	}
	msg, err := m.toBytes()
	if err != nil {
		return err
	}
	return sendMail(s.Host, s.auth, s.From, rcpts, msg, s.TLSMode, s.Timeout)
}

// default set ContentType to text/plain; charset=UTF-8.
// subject: may contain non-ASCII text, it is MIME encoded when needed.
// A subject that is already MIME encoded is sent unchanged.
// body: use \r\n to make newline.
func NewMessage(from, subject, body string) *Message {
	return &Message{ContentType: "text/plain; charset=UTF-8", From: from, Subject: subject, Body: body, Attachments: make(map[string][]byte)}
}

// fs: set the files path
// A file whose name is already attached is numbered, e.g. "report (1).xlsx",
// unless its content is the same too.
func (m *Message) AttachFiles(files []string) error {
	if m.Attachments == nil {
		m.Attachments = make(map[string][]byte)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}

		_, fileName := filepath.Split(f)
		m.attach(fileName, b)
	}
	return nil
}

func (m *Message) attach(name string, data []byte) {
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	if base == "" { // such as ".env"
		base, ext = name, ""
	}
	unique := name
	for i := 1; ; i++ {
		old, taken := m.Attachments[unique]
		if !taken {
			break
		}
		if bytes.Equal(old, data) {
			return
		}
		unique = fmt.Sprintf("%s (%d)%s", base, i, ext)
	}
	m.Attachments[unique] = data
}

func (m *Message) toBytes() ([]byte, error) {
	from := strings.TrimSpace(m.From)
	to := strings.Join(cleanAddrs(m.To), ", ")
	cc := strings.Join(cleanAddrs(m.CC), ", ")
	for _, v := range []string{from, to, cc, m.ContentType} {
		if err := validateLine(v); err != nil {
			return nil, err
		}
	}

	id, err := newMessageID(from)
	if err != nil {
		return nil, err
	}

	buf := bytes.NewBuffer(nil)
	fmt.Fprintf(buf, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	fmt.Fprintf(buf, "Message-ID: %s\r\n", id)
	fmt.Fprintf(buf, "From: %s\r\n", from)
	fmt.Fprintf(buf, "Subject: %s\r\n", encodeHeader(m.Subject))
	if to != "" {
		fmt.Fprintf(buf, "To: %s\r\n", to)
	}
	if cc != "" {
		fmt.Fprintf(buf, "Cc: %s\r\n", cc)
	}
	buf.WriteString("MIME-Version: 1.0\r\n")

	if len(m.Attachments) == 0 {
		fmt.Fprintf(buf, "Content-Type: %s\r\n\r\n", m.ContentType)
		buf.WriteString(m.Body)
		return buf.Bytes(), nil
	}

	writer := multipart.NewWriter(buf)
	fmt.Fprintf(buf, "Content-Type: multipart/mixed; boundary=%s\r\n\r\n", writer.Boundary())

	part, err := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {m.ContentType}})
	if err != nil {
		return nil, err
	}
	if _, err := part.Write([]byte(m.Body)); err != nil {
		return nil, err
	}

	names := make([]string, 0, len(m.Attachments))
	for name := range m.Attachments {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		data := m.Attachments[name]
		part, err := writer.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {http.DetectContentType(data)},
			"Content-Transfer-Encoding": {"base64"},
			"Content-Disposition":       {attachmentDisposition(name)},
		})
		if err != nil {
			return nil, err
		}
		if _, err := part.Write(encodeBase64Lines(data)); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

var domainName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)

// newMessageID returns a unique Message-ID in the domain of the from address.
func newMessageID(from string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	domain := strings.TrimSuffix(from[strings.LastIndex(from, "@")+1:], ">")
	if !strings.Contains(from, "@") || !domainName.MatchString(domain) {
		domain = "localhost"
	}
	return fmt.Sprintf("<%x@%s>", b, domain), nil
}

// cleanAddrs merges address lists, dropping blanks and duplicates.
func cleanAddrs(lists ...[]string) []string {
	var out []string
	seen := map[string]bool{}
	for _, list := range lists {
		for _, addr := range list {
			addr = strings.TrimSpace(addr)
			if addr == "" || seen[addr] {
				continue
			}
			seen[addr] = true
			out = append(out, addr)
		}
	}
	return out
}

var (
	lineBreaks  = regexp.MustCompile(`[ \t]*[\r\n]+[ \t]*`)
	encodedWord = regexp.MustCompile(`=\?[^?\s]+\?[bBqQ]\?[^?\s]*\?=`)
)

// encodeHeader makes s safe to use as a header value. Line breaks become
// spaces, and non-ASCII text is MIME encoded (RFC 2047). Parts of s that are
// already encoded are kept, so nothing is encoded twice.
func encodeHeader(s string) string {
	s = lineBreaks.ReplaceAllString(s, " ")
	if isASCII(s) {
		return s
	}

	var words []string
	addText := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		if isASCII(text) {
			words = append(words, strings.TrimSpace(text))
			return
		}
		encoded := mime.BEncoding.Encode("UTF-8", text)
		words = append(words, strings.Fields(encoded)...)
	}
	pos := 0
	for _, loc := range encodedWord.FindAllStringIndex(s, -1) {
		addText(s[pos:loc[0]])
		words = append(words, s[loc[0]:loc[1]])
		pos = loc[1]
	}
	addText(s[pos:])
	// Fold between words to keep header lines short.
	return strings.Join(words, "\r\n ")
}

func attachmentDisposition(name string) string {
	name = lineBreaks.ReplaceAllString(name, " ")
	if isASCII(name) {
		return `attachment; filename="` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(name) + `"`
	}
	// filename* (RFC 2231) is the standard form; the encoded filename is
	// for older mail clients that do not understand it.
	return fmt.Sprintf("attachment; filename=\"%s\";\r\n filename*=UTF-8''%s",
		mime.BEncoding.Encode("UTF-8", name), percentEncode(name))
}

func percentEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-._~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// encodeBase64Lines encodes data as base64 with at most 76 characters per line.
func encodeBase64Lines(data []byte) []byte {
	const lineLen = 76
	encoded := base64.StdEncoding.EncodeToString(data)
	var b bytes.Buffer
	for len(encoded) > lineLen {
		b.WriteString(encoded[:lineLen])
		b.WriteString("\r\n")
		encoded = encoded[lineLen:]
	}
	b.WriteString(encoded)
	return b.Bytes()
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
