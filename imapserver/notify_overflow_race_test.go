package imapserver_test

import (
	"bytes"
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
	"github.com/migadu/go-imap/imapserver/imapmemserver"
)

// overflowSession declares a notification overflow when asked to, and has an
// update pending for the next Poll.
type overflowSession struct {
	imapserver.SessionNotify
	overflow chan struct{}
	pending  atomic.Bool
}

func (s *overflowSession) NotifyPoll(ctx context.Context, w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	select {
	case <-s.overflow:
		return w.WriteNotificationOverflow()
	case <-stop:
	case <-ctx.Done():
	}
	return nil
}

func (s *overflowSession) Poll(ctx context.Context, w *imapserver.UpdateWriter, allowExpunge bool) error {
	if s.pending.CompareAndSwap(true, false) {
		return w.WriteNumMessages(42)
	}
	return nil
}

// stallOverflowConn sends the overflow response, but only returns to the writer
// once the next command has been received and had time to run.
type stallOverflowConn struct {
	net.Conn
	before   bool // stall before sending the response rather than after
	stalling atomic.Bool
	received chan struct{}
}

func (c *stallOverflowConn) Write(b []byte) (int, error) {
	if !bytes.Contains(b, []byte("NOTIFICATIONOVERFLOW")) {
		return c.Conn.Write(b)
	}
	// Set this first: the client can answer before Write returns.
	c.stalling.Store(true)
	stall := func() {
		select {
		case <-c.received:
			time.Sleep(50 * time.Millisecond)
		case <-time.After(5 * time.Second):
		}
	}
	if c.before {
		stall()
		return c.Conn.Write(b)
	}
	n, err := c.Conn.Write(b)
	stall()
	return n, err
}

func (c *stallOverflowConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && c.stalling.CompareAndSwap(true, false) {
		close(c.received)
	}
	return n, err
}

type stallOverflowListener struct {
	net.Listener
	before bool
	conns  chan *stallOverflowConn
}

func (ln stallOverflowListener) Accept() (net.Conn, error) {
	conn, err := ln.Listener.Accept()
	if err != nil {
		return nil, err
	}
	c := &stallOverflowConn{Conn: conn, before: ln.before, received: make(chan struct{})}
	ln.conns <- c
	return c, nil
}

// Once notifications are off, updates are reported while a command runs, as
// before NOTIFY was used. RFC 5465 §5.8 doesn't require this, see
// UpdateWriter.WriteNotificationOverflow. It must hold as soon as the client can
// see the response, even if it is faster than the goroutine writing it.
func TestNotifyOverflowOrder(t *testing.T) {
	for _, before := range []bool{false, true} {
		name := "command after overflow"
		if before {
			name = "command during overflow"
		}
		t.Run(name, func(t *testing.T) {
			memServer := imapmemserver.New()
			memServer.AddUser(imapmemserver.NewUser("user", "pass"))
			sess := &overflowSession{
				SessionNotify: memServer.NewSession().(imapserver.SessionNotify),
				overflow:      make(chan struct{}),
			}
			srv := imapserver.New(&imapserver.Options{
				NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
					return sess, nil, nil
				},
				Caps:         imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapNotify: {}},
				InsecureAuth: true,
			})
			defer srv.Close()
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			conns := make(chan *stallOverflowConn, 1)
			go srv.Serve(stallOverflowListener{ln, before, conns})

			c := dialNotifyTest(t, ln.Addr().String())
			defer c.close()
			conn := <-conns
			c.login(t)
			for _, cmd := range []string{"CREATE INBOX", "SELECT INBOX", "NOTIFY NONE"} {
				if resp := c.cmd("%s", cmd); !strings.Contains(resp, " OK ") {
					t.Fatalf("%s: %q", cmd, resp)
				}
			}
			sess.pending.Store(true)
			if resp := c.cmd("NOOP"); strings.Contains(resp, "EXISTS") {
				t.Fatalf("NOTIFY NONE did not suppress the update: %q", resp)
			}

			close(sess.overflow)
			var got string
			if before {
				for !conn.stalling.Load() {
					time.Sleep(time.Millisecond)
				}
			} else if got, err = c.readLine(5 * time.Second); err != nil {
				t.Fatal(err)
			}
			got += c.cmd("NOOP")

			overflow, exists := strings.Index(got, "[NOTIFICATIONOVERFLOW]"), strings.Index(got, "* 42 EXISTS")
			if overflow < 0 || exists < overflow {
				t.Errorf("got %q, want the overflow response followed by EXISTS", got)
			}
		})
	}
}
