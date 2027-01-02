package storage

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

var (
	// imapResponseTimeout ends a session whose server sends nothing and takes no
	// data for this long during an operation. Searching a large folder can take
	// some minutes.
	imapResponseTimeout = 5 * time.Minute
	// imapLogoutTimeout limits the polite end of a session.
	imapLogoutTimeout = 10 * time.Second
)

// imapConn is the network connection of an IMAP session. go-imap waits without a
// deadline for the next response, because a session may idle between commands.
// This connection adds one while an operation is running.
type imapConn struct {
	net.Conn
	sessions *imapSessions

	mu sync.Mutex
	// bounded tells that the user of the connection has set a read deadline.
	bounded bool
	busy    bool
}

func (c *imapConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bounded = !t.IsZero()
	if c.bounded {
		return c.Conn.SetReadDeadline(t)
	}
	return c.applyLocked()
}

func (c *imapConn) SetDeadline(t time.Time) error {
	if err := c.Conn.SetWriteDeadline(t); err != nil {
		return err
	}
	return c.SetReadDeadline(t)
}

func (c *imapConn) setBusy(busy bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.busy = busy
	_ = c.applyLocked()
}

// applyLocked also changes the deadline of a read that is already waiting.
func (c *imapConn) applyLocked() error {
	if c.bounded {
		return nil
	}
	if c.busy {
		return c.Conn.SetReadDeadline(time.Now().Add(imapResponseTimeout))
	}
	return c.Conn.SetReadDeadline(time.Time{})
}

func (c *imapConn) progress(n int) {
	if n == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.busy {
		_ = c.applyLocked()
	}
}

func (c *imapConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.progress(n)
	return n, err
}

func (c *imapConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.progress(n)
	return n, err
}

func (c *imapConn) Close() error {
	c.sessions.remove(c)
	return c.Conn.Close()
}

// imapSessions tracks the open connections of a provider. Unlike the other
// fields it can be used without holding the lock of the provider, so that a
// cancelled operation can be ended while it waits for the server.
type imapSessions struct {
	mu    sync.Mutex
	conns map[*imapConn]struct{}
	busy  bool
}

func (s *imapSessions) add(conn net.Conn) *imapConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := &imapConn{Conn: conn, sessions: s}
	if s.conns == nil {
		s.conns = make(map[*imapConn]struct{})
	}
	s.conns[c] = struct{}{}
	c.setBusy(s.busy)
	return c
}

func (s *imapSessions) remove(c *imapConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, c)
}

func (s *imapSessions) setBusy(busy bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.busy = busy
	for c := range s.conns {
		c.setBusy(busy)
	}
}

func (s *imapSessions) closeAll() {
	s.mu.Lock()
	conns := make([]*imapConn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// beginLocked starts an operation that talks to the server. Until the returned
// function is called, cancelling ctx closes the sessions, and a server that stops
// answering runs into imapResponseTimeout.
func (p *IMAPProvider) beginLocked(ctx context.Context) (end func()) {
	p.sessions.setBusy(true)
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(closed)
		p.sessions.closeAll()
	})
	return func() {
		if !stop() {
			// Do not leave a session to the next operation that is just being closed.
			<-closed
			p.closeLocked()
		}
		p.sessions.setBusy(false)
	}
}

// imapOperationError adds the reason to a session that ended because ctx did.
func imapOperationError(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil || errors.Is(err, ctx.Err()) {
		return err
	}
	return fmt.Errorf("%w: %w", err, ctx.Err())
}
