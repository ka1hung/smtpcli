package smtpcli

import (
	"bufio"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type modeServer struct {
	implicit bool // TLS from the first byte
	starttls bool // offer STARTTLS
}

type modeResult struct {
	authTLS, dataTLS bool // was the connection encrypted at that point
	auth, data       bool
}

func sendMode(t *testing.T, srv modeServer, mode TLSMode, user, pass string) (modeResult, error) {
	t.Helper()
	hs := httptest.NewTLSServer(nil) // only for its self-signed certificate
	cfg := &tls.Config{Certificates: hs.TLS.Certificates}
	hs.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan modeResult, 1)
	go func() {
		var got modeResult
		defer func() { done <- got }()
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { conn.Close() }()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		secure := srv.implicit
		if srv.implicit {
			conn = tls.Server(conn, cfg)
		}
		r := bufio.NewReader(conn)
		reply := func(s string) { io.WriteString(conn, s+"\r\n") }
		reply("220 fake")
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(line, "EHLO"):
				if srv.starttls && !secure {
					reply("250-fake\r\n250-STARTTLS\r\n250 AUTH PLAIN")
				} else {
					reply("250-fake\r\n250 AUTH PLAIN")
				}
			case line == "STARTTLS":
				reply("220 go")
				conn = tls.Server(conn, cfg)
				r = bufio.NewReader(conn)
				secure = true
			case strings.HasPrefix(line, "AUTH"):
				got.auth, got.authTLS = true, secure
				reply("235 ok")
			case line == "DATA":
				reply("354 go")
				for line != "." {
					l, err := r.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimSpace(l)
				}
				got.data, got.dataTLS = true, secure
				reply("250 ok")
			case line == "QUIT":
				reply("221 bye")
				return
			default:
				reply("250 ok")
			}
		}
	}()
	s := NewServer("127.0.0.1", ln.Addr().(*net.TCPAddr).Port, "from@example.com", user, pass)
	s.TLSMode = mode
	err = s.Send(newMsg("hi"))
	ln.Close()
	return <-done, err
}

func setInsecure(t *testing.T, v bool) {
	old := InsecureMode
	InsecureMode = v
	t.Cleanup(func() { InsecureMode = old })
}

func TestTLSModes(t *testing.T) {
	setInsecure(t, true) // the test certificate is self-signed
	plain, start, implicit := modeServer{}, modeServer{starttls: true}, modeServer{implicit: true}
	for _, tc := range []struct {
		name    string
		srv     modeServer
		mode    TLSMode
		ok, tls bool
	}{
		{"auto, starttls offered", start, TLSAuto, true, true},
		{"auto, not offered", plain, TLSAuto, true, false},
		{"none", plain, TLSNone, true, false},
		{"none, starttls offered", start, TLSNone, true, false},
		{"starttls", start, TLSStartTLS, true, true},
		{"starttls, not offered", plain, TLSStartTLS, false, false},
		{"implicit", implicit, TLSImplicit, true, true},
		{"implicit to clear text server", plain, TLSImplicit, false, false},
		{"unknown mode", plain, TLSMode(99), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sendMode(t, tc.srv, tc.mode, "u", "p")
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok = %v", err, tc.ok)
			}
			if got.data != tc.ok || got.auth != tc.ok {
				t.Errorf("got %+v, want sent = %v", got, tc.ok)
			}
			if got.dataTLS != tc.tls || got.authTLS != tc.tls {
				t.Errorf("got %+v, want encrypted = %v", got, tc.tls)
			}
		})
	}
}

func TestSelfSignedRejectedByDefault(t *testing.T) {
	setInsecure(t, false)
	for mode, srv := range map[TLSMode]modeServer{
		TLSStartTLS: {starttls: true},
		TLSImplicit: {implicit: true},
	} {
		if got, err := sendMode(t, srv, mode, "u", "p"); err == nil || got.auth || got.data {
			t.Errorf("mode %d: err = %v, got %+v; want certificate error", mode, err, got)
		}
	}
}

// PlainAuth always trusts localhost, so check the clear text rule directly.
func TestClearTextPassword(t *testing.T) {
	setInsecure(t, false)
	info := &ServerInfo{Name: "mail.example.com"}
	a := PlainAuth("", "u", "p", "mail.example.com")
	if _, _, err := a.Start(info); err == nil {
		t.Error("password allowed in clear text without TLSNone")
	}
	if _, _, err := (clearTextAuth{a}).Start(info); err != nil {
		t.Errorf("TLSNone: %v", err)
	}
	if info.TLS {
		t.Error("ServerInfo was modified")
	}
}

func TestTimeout(t *testing.T) {
	if s := NewServer("h", 25, "f", "", ""); s.Timeout != 0 || DefaultTimeout != 30*time.Second {
		t.Errorf("default timeout changed")
	}
	const reply = "250 ok\r\n"
	// The server answers this many commands and then goes silent.
	for name, answers := range map[string][]string{
		"greeting": {},
		"ehlo":     {"220 fake\r\n"},
		"mail":     {"220 fake\r\n", reply},
		"data end": {"220 fake\r\n", reply, reply, reply, "354 go\r\n"},
	} {
		for _, mode := range []TLSMode{TLSAuto, TLSNone, TLSStartTLS, TLSImplicit} {
			if mode > TLSNone && name != "greeting" {
				continue // these modes stop earlier with another error
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			stop := make(chan struct{})
			go func(answers []string) {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				r := bufio.NewReader(conn)
				for i, a := range answers {
					if i > 0 {
						r.ReadString('\n')
					}
					io.WriteString(conn, a)
				}
				<-stop
			}(answers)
			s := NewServer("127.0.0.1", ln.Addr().(*net.TCPAddr).Port, "from@example.com", "", "")
			s.TLSMode, s.Timeout = mode, 150*time.Millisecond
			done := make(chan error, 1)
			go func() { done <- s.Send(newMsg("hi")) }()
			select {
			case err := <-done:
				var ne net.Error
				if !errors.As(err, &ne) || !ne.Timeout() {
					t.Errorf("%s, mode %d: err = %v, want a timeout", name, mode, err)
				}
			case <-time.After(3 * time.Second):
				t.Errorf("%s, mode %d: still waiting", name, mode)
			}
			close(stop)
			ln.Close()
		}
	}
}

// A mail that keeps moving may take longer in total than Timeout.
func TestTimeoutIsPerStep(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		for _, a := range []string{"220 a", "250 a", "250 a", "250 a", "354 a", "250 a", "221 a"} {
			time.Sleep(150 * time.Millisecond)
			io.WriteString(conn, a+"\r\n")
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if a != "354 a" || l == ".\r\n" {
					break
				}
			}
		}
	}()
	s := NewServer("127.0.0.1", ln.Addr().(*net.TCPAddr).Port, "from@example.com", "", "")
	s.Timeout = 600 * time.Millisecond
	start := time.Now()
	if err := s.Send(newMsg("hi")); err != nil {
		t.Error(err)
	}
	if time.Since(start) < s.Timeout {
		t.Error("test finished too fast to prove anything")
	}
}
