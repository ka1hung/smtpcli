package smtpcli

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type received struct {
	rcpts []string
	data  string
}

// send delivers m to a local fake SMTP server and returns what the server got.
// No real mail is sent.
func send(t *testing.T, m *Message) (received, error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	done := make(chan received, 1)
	go func() {
		var got received
		defer func() { done <- got }()
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		r := bufio.NewReader(conn)
		reply := func(s string) { io.WriteString(conn, s+"\r\n") }
		reply("220 fake")
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(line, "RCPT TO:"):
				got.rcpts = append(got.rcpts, strings.Trim(line[len("RCPT TO:"):], "<>"))
				reply("250 ok")
			case line == "DATA":
				reply("354 go")
				for {
					l, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if l == ".\r\n" {
						break
					}
					got.data += strings.TrimPrefix(l, ".")
				}
				reply("250 ok")
			case line == "QUIT":
				reply("221 bye")
				return
			default:
				reply("250 ok")
			}
		}
	}()

	s := NewServer("127.0.0.1", ln.Addr().(*net.TCPAddr).Port, "from@example.com", "", "")
	err = s.Send(m)
	ln.Close()
	return <-done, err
}

func mustSend(t *testing.T, m *Message) (received, *mail.Message) {
	t.Helper()
	got, err := send(t, m)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	parsed, err := mail.ReadMessage(strings.NewReader(got.data))
	if err != nil {
		t.Fatalf("parse mail: %v\n%s", err, got.data)
	}
	return got, parsed
}

func newMsg(subject string) *Message {
	m := NewMessage("from@example.com", subject, "內文 body")
	m.To = []string{"to@example.com"}
	return m
}

func TestRecipients(t *testing.T) {
	m := newMsg("hi")
	m.To = []string{"a@example.com", " b@example.com ", ""}
	m.CC = []string{"c@example.com", "a@example.com"}
	m.BCC = []string{"secret@example.com"}
	got, parsed := mustSend(t, m)

	want := []string{"a@example.com", "b@example.com", "c@example.com", "secret@example.com"}
	if !reflect.DeepEqual(got.rcpts, want) {
		t.Errorf("rcpts = %q, want %q", got.rcpts, want)
	}
	if strings.Contains(got.data, "secret@") || parsed.Header.Get("Bcc") != "" {
		t.Errorf("BCC leaked into message:\n%s", got.data)
	}
	if to := parsed.Header.Get("To"); to != "a@example.com, b@example.com" {
		t.Errorf("To = %q", to)
	}
	if cc := parsed.Header.Get("Cc"); cc != "c@example.com, a@example.com" {
		t.Errorf("Cc = %q", cc)
	}
}

func TestBccOnly(t *testing.T) {
	m := newMsg("hi")
	m.To, m.BCC = nil, []string{"secret@example.com"}
	got, _ := mustSend(t, m)
	if len(got.rcpts) != 1 || strings.Contains(got.data, "secret@") {
		t.Errorf("rcpts = %q, data:\n%s", got.rcpts, got.data)
	}
}

func TestNoRecipients(t *testing.T) {
	m := newMsg("hi")
	m.To = []string{" "}
	if _, err := send(t, m); err == nil {
		t.Error("want an error")
	}
}

func TestSubject(t *testing.T) {
	encoded := mime.BEncoding.Encode("UTF-8", "設備告警")
	long := strings.Repeat("設備離線告警", 60)
	for _, tc := range []struct {
		name, in, want string
		verbatim       bool
	}{
		{"ascii", "Device alarm #1", "Device alarm #1", true},
		{"already encoded B", encoded, "設備告警", true},
		{"already encoded Q", mime.QEncoding.Encode("UTF-8", "設備告警"), "設備告警", true},
		{"already encoded long", mime.BEncoding.Encode("UTF-8", long), long, true},
		{"chinese", "設備告警 A1", "設備告警 A1", false},
		{"long chinese", long, long, false},
		{"encoded then raw", encoded + " 離線", "設備告警 離線", false},
		{"raw then encoded", "離線 " + encoded, "離線 設備告警", false},
		{"looks encoded but is not", "=? 告警 ?=", "=? 告警 ?=", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, parsed := mustSend(t, newMsg(tc.in))
			raw := parsed.Header.Get("Subject")
			dec, err := new(mime.WordDecoder).DecodeHeader(raw)
			if err != nil || dec != tc.want {
				t.Errorf("decoded %q, %v; want %q", dec, err, tc.want)
			}
			if tc.verbatim && raw != tc.in {
				t.Errorf("subject was changed: %q -> %q", tc.in, raw)
			}
			header := got.data[:strings.Index(got.data, "\r\n\r\n")]
			for _, line := range strings.Split(header, "\r\n") {
				if len(line) > 998 && !tc.verbatim {
					t.Errorf("header line has %d bytes", len(line))
				}
				for _, c := range []byte(line) {
					if c >= 0x80 {
						t.Fatalf("raw non-ASCII in header line %q", line)
					}
				}
			}
		})
	}
}

func TestHeaderInjection(t *testing.T) {
	for _, nl := range []string{"\n", "\r\n", "\r"} {
		_, parsed := mustSend(t, newMsg("alarm"+nl+"X-Evil: 1"))
		if parsed.Header.Get("X-Evil") != "" {
			t.Errorf("header injected through subject with %q", nl)
		}
		if s := parsed.Header.Get("Subject"); s != "alarm X-Evil: 1" {
			t.Errorf("Subject = %q", s)
		}
	}
	for name, set := range map[string]func(*Message){
		"from":        func(m *Message) { m.From = "a@example.com\nX-Evil: 1" },
		"to":          func(m *Message) { m.To = []string{"a@example.com\nX-Evil: 1"} },
		"cc":          func(m *Message) { m.CC = []string{"a@example.com\nX-Evil: 1"} },
		"contentType": func(m *Message) { m.ContentType = "text/plain\nX-Evil: 1" },
	} {
		m := newMsg("hi")
		set(m)
		if got, err := send(t, m); err == nil || got.data != "" {
			t.Errorf("%s: err = %v, want an error and nothing sent", name, err)
		}
	}
}

func TestNoAttachment(t *testing.T) {
	_, parsed := mustSend(t, newMsg("hi"))
	body, _ := io.ReadAll(parsed.Body)
	if ct := parsed.Header.Get("Content-Type"); ct != "text/plain; charset=UTF-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if strings.TrimSpace(string(body)) != "內文 body" {
		t.Errorf("body = %q", body)
	}
}

func TestAttachments(t *testing.T) {
	big := bytes.Repeat([]byte{0, 1, 2, 250, 251}, 2000)
	for name, files := range map[string]map[string][]byte{
		"one":  {"日報表 1.xlsx": big},
		"many": {"a.txt": []byte("abc"), "b c.bin": big, "中文.png": []byte("png"), `q"uote.txt`: []byte("q"), "empty.txt": {}},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMsg("hi")
			m.ContentType = "text/html; charset=utf-8"
			m.Attachments = files
			got, parsed := mustSend(t, m)
			for _, line := range strings.Split(got.data, "\r\n") {
				if len(line) > 998 {
					t.Errorf("line has %d bytes", len(line))
				}
			}
			mt, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
			if err != nil || mt != "multipart/mixed" {
				t.Fatalf("Content-Type: %q, %v", mt, err)
			}
			mr := multipart.NewReader(parsed.Body, params["boundary"])
			p, err := mr.NextPart()
			if err != nil {
				t.Fatalf("body part: %v\n%s", err, got.data)
			}
			body, _ := io.ReadAll(p)
			if p.Header.Get("Content-Type") != m.ContentType || string(body) != m.Body {
				t.Errorf("body part = %q %q", p.Header.Get("Content-Type"), body)
			}
			seen := map[string][]byte{}
			for {
				p, err := mr.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("attachment part: %v", err)
				}
				_, cd, err := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
				if err != nil {
					t.Fatalf("Content-Disposition %q: %v", p.Header.Get("Content-Disposition"), err)
				}
				b, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, p))
				if err != nil {
					t.Fatal(err)
				}
				seen[cd["filename"]] = b
			}
			if len(seen) != len(files) {
				t.Errorf("got %d attachments, want %d", len(seen), len(files))
			}
			for n, want := range files {
				if b, ok := seen[n]; !ok || !bytes.Equal(b, want) {
					t.Errorf("attachment %q missing or different", n)
				}
			}
		})
	}
}

func TestAttachmentNameInjection(t *testing.T) {
	m := newMsg("hi")
	m.Attachments["a\r\nX-Evil: 1.txt"] = []byte("x")
	got, _ := mustSend(t, m)
	if strings.Contains(got.data, "\nX-Evil") {
		t.Errorf("header injected through file name:\n%s", got.data)
	}
}

func TestAttachFilesOnLiteralMessage(t *testing.T) {
	f := filepath.Join(t.TempDir(), "x.txt")
	if err := os.WriteFile(f, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("panic: %v", r)
		}
	}()
	m := &Message{}
	if err := m.AttachFiles([]string{f}); err != nil {
		t.Fatal(err)
	}
	if string(m.Attachments["x.txt"]) != "abc" {
		t.Error("file not attached")
	}
}

func TestAttachFilesSameName(t *testing.T) {
	write := func(name, content string) string {
		f := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	files := []string{
		write("日報.xlsx", "one"), write("日報.xlsx", "two"), write("日報 (1).xlsx", "named"),
		write("日報.xlsx", "three"), write("日報.xlsx", "two"), // same name and content: once
		write("README", "a"), write("README", "b"),
		write(".env", "a"), write(".env", "b"),
	}
	m := newMsg("hi")
	// Two calls behave the same as one.
	for _, part := range [][]string{files[:3], files[3:]} {
		if err := m.AttachFiles(part); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string][]byte{
		"日報.xlsx": []byte("one"), "日報 (1).xlsx": []byte("two"),
		"日報 (1) (1).xlsx": []byte("named"), "日報 (2).xlsx": []byte("three"),
		"README": []byte("a"), "README (1)": []byte("b"),
		".env": []byte("a"), ".env (1)": []byte("b"),
	}
	if !reflect.DeepEqual(m.Attachments, want) {
		t.Errorf("got %q\nwant %q", m.Attachments, want)
	}
}
