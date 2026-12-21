package smtpcli

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"time"
)

// TLSMode selects how the connection to the server is encrypted.
// It is independent of the port: servers do not always follow the usual
// 25/587/465 convention, so the port is never used to guess the mode.
type TLSMode int

const (
	// TLSAuto uses STARTTLS when the server offers it and otherwise
	// continues without encryption. This is the default.
	TLSAuto TLSMode = iota
	// TLSNone never encrypts, even if the server offers STARTTLS.
	// The mail AND the password are sent in clear text, so use it only on
	// a network you trust.
	TLSNone
	// TLSStartTLS connects in clear text and then upgrades with STARTTLS.
	// Sending fails if the server does not offer it.
	TLSStartTLS
	// TLSImplicit encrypts from the first byte (often called SSL or SMTPS).
	TLSImplicit
)

// DefaultTimeout is used when Sender.Timeout is not set.
const DefaultTimeout = 30 * time.Second

// timeoutConn fails any single read or write that takes longer than timeout.
// The limit is per step, so a large mail may take longer in total as long as
// data keeps moving.
type timeoutConn struct {
	net.Conn
	timeout time.Duration
}

func (c *timeoutConn) Read(b []byte) (int, error) {
	c.Conn.SetReadDeadline(time.Now().Add(c.timeout))
	return c.Conn.Read(b)
}

func (c *timeoutConn) Write(b []byte) (int, error) {
	c.Conn.SetWriteDeadline(time.Now().Add(c.timeout))
	return c.Conn.Write(b)
}

func dialMode(addr string, mode TLSMode, timeout time.Duration) (*Client, error) {
	switch mode {
	case TLSAuto, TLSNone, TLSStartTLS, TLSImplicit:
	default:
		return nil, fmt.Errorf("smtpcli: unknown TLSMode %d", mode)
	}

	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, err
	}
	conn = &timeoutConn{Conn: conn, timeout: timeout}
	if mode == TLSImplicit {
		tc := tls.Client(conn, tlsConfig(host))
		if err := tc.Handshake(); err != nil {
			conn.Close()
			return nil, fmt.Errorf("smtpcli: TLS handshake failed (does this port expect TLSStartTLS or TLSNone?): %w", err)
		}
		conn = tc
	}
	c, err := NewClient(conn, host)
	if err != nil {
		return nil, fmt.Errorf("smtpcli: no SMTP greeting from server (is the TLSMode right for this port?): %w", err)
	}
	return c, nil
}

func tlsConfig(host string) *tls.Config {
	return &tls.Config{ServerName: host, InsecureSkipVerify: InsecureMode}
}

// clearTextAuth allows PlainAuth on an unencrypted connection. It is used only
// when the caller explicitly chose TLSNone.
type clearTextAuth struct{ Auth }

func (a clearTextAuth) Start(server *ServerInfo) (string, []byte, error) {
	s := *server
	s.TLS = true
	return a.Auth.Start(&s)
}

var errNoStartTLS = errors.New("smtpcli: server does not offer STARTTLS")
