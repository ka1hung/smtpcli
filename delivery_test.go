package smtpcli

import (
	"bufio"
	"io"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestDateAndMessageID(t *testing.T) {
	valid := regexp.MustCompile(`^<[0-9a-f]{32}@[A-Za-z0-9.-]+>$`)
	seen := map[string]bool{}
	for from, domain := range map[string]string{
		"from@example.com":          "example.com",
		"Alarm <alarm@example.com>": "example.com",
		"no-domain":                 "localhost",
		"a@例子.tw":                   "localhost",
		"a@bad domain":              "localhost",
	} {
		m := newMsg("hi")
		m.From = from
		for i := 0; i < 2; i++ {
			_, parsed := mustSend(t, m)
			d, err := parsed.Header.Date()
			if err != nil || time.Since(d) > time.Minute || time.Until(d) > time.Minute {
				t.Errorf("Date = %q, %v", parsed.Header.Get("Date"), err)
			}
			id := parsed.Header.Get("Message-Id")
			if !valid.MatchString(id) || !strings.HasSuffix(id, "@"+domain+">") {
				t.Errorf("from %q: Message-ID = %q", from, id)
			}
			if seen[id] {
				t.Errorf("Message-ID %q used twice", id)
			}
			seen[id] = true
		}
	}
}

// sendQuit uses a server that answers the end of DATA with dataReply and then
// handles QUIT as told: "" drops the connection, "hang" never answers.
func sendQuit(t *testing.T, dataReply, quit string) error {
	t.Helper()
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
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		r := bufio.NewReader(conn)
		io.WriteString(conn, "220 fake\r\n")
		inData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			switch {
			case inData && line == ".":
				inData = false
				if dataReply == "" {
					return
				}
				io.WriteString(conn, dataReply+"\r\n")
			case inData:
			case line == "DATA":
				inData = true
				io.WriteString(conn, "354 go\r\n")
			case line == "QUIT" && quit == "":
				return
			case line == "QUIT" && quit == "hang":
				r.ReadByte()
				return
			case line == "QUIT":
				io.WriteString(conn, quit+"\r\n")
			default:
				io.WriteString(conn, "250 ok\r\n")
			}
		}
	}()
	s := NewServer("127.0.0.1", ln.Addr().(*net.TCPAddr).Port, "from@example.com", "", "")
	s.Timeout = 200 * time.Millisecond
	return s.Send(newMsg("hi"))
}

func TestAcceptedMailIsSuccess(t *testing.T) {
	for _, quit := range []string{"221 bye", "", "421 error", "hang"} {
		start := time.Now()
		if err := sendQuit(t, "250 accepted", quit); err != nil {
			t.Errorf("QUIT %q: accepted mail reported as failed: %v", quit, err)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("QUIT %q took %v", quit, d)
		}
	}
}

func TestRejectedMailIsFailure(t *testing.T) {
	for _, reply := range []string{"554 rejected", "451 try later", ""} {
		if err := sendQuit(t, reply, "221 bye"); err == nil {
			t.Errorf("DATA reply %q: want an error", reply)
		}
	}
}
