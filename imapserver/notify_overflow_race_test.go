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
	timedOut atomic.Bool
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
			c.timedOut.Store(true)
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

// writeHookConn calls hook with what the server is about to write.
type writeHookConn struct {
	net.Conn
	hook func(b []byte)
}

func (c *writeHookConn) Write(b []byte) (int, error) {
	c.hook(b)
	return c.Conn.Write(b)
}

// writeHookListener is used by pointer: Server.Serve needs listeners to be
// comparable.
type writeHookListener struct {
	net.Listener
	hook func(b []byte)
}

func (ln *writeHookListener) Accept() (net.Conn, error) {
	conn, err := ln.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &writeHookConn{conn, ln.hook}, nil
}

// newOverflowTest starts a server whose session declares an overflow once
// overflow is closed. On the returned connection, NOTIFY NONE is keeping back
// an update for the selected mailbox.
func newOverflowTest(t *testing.T, overflow chan struct{}, wrap func(net.Listener) net.Listener) *notifyTestConn {
	t.Helper()
	memServer := imapmemserver.New()
	memServer.AddUser(imapmemserver.NewUser("user", "pass"))
	sess := &overflowSession{
		SessionNotify: memServer.NewSession().(imapserver.SessionNotify),
		overflow:      overflow,
	}
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return sess, nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapNotify: {}},
		InsecureAuth: true,
	})
	t.Cleanup(func() { srv.Close() })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(wrap(ln))

	c := dialNotifyTest(t, ln.Addr().String())
	t.Cleanup(c.close)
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
	return c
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
			overflow := make(chan struct{})
			conns := make(chan *stallOverflowConn, 1)
			c := newOverflowTest(t, overflow, func(ln net.Listener) net.Listener {
				return stallOverflowListener{ln, before, conns}
			})
			conn := <-conns

			close(overflow)
			var got string
			var err error
			if before {
				deadline := time.Now().Add(5 * time.Second)
				for !conn.stalling.Load() {
					if time.Now().After(deadline) {
						t.Fatal("the overflow response was never written")
					}
					time.Sleep(time.Millisecond)
				}
			} else if got, err = c.readLine(5 * time.Second); err != nil {
				t.Fatal(err)
			}
			got += c.cmd("NOOP")

			// Otherwise the command didn't run while the response was held back.
			select {
			case <-conn.received:
			default:
				t.Fatal("the overflow response was not held back")
			}
			if conn.timedOut.Load() {
				t.Fatal("the command arrived too late")
			}

			response, exists := strings.Index(got, "[NOTIFICATIONOVERFLOW]"), strings.Index(got, "* 42 EXISTS")
			if response < 0 || exists < response {
				t.Errorf("got %q, want the overflow response followed by EXISTS", got)
			}
		})
	}
}

// The updates an overflow releases must not reach the client before the
// overflow response. The overflow is declared while a command is writing, so
// the command looks for updates as soon as the pump may write. If delivery
// resumed before the pump has the response encoder, the command would usually
// win and report the new message first.
func TestNotifyOverflowNotOvertaken(t *testing.T) {
	for i := 0; i < 5; i++ {
		overflow := make(chan struct{})
		var armed atomic.Bool
		c := newOverflowTest(t, overflow, func(ln net.Listener) net.Listener {
			return &writeHookListener{ln, func(b []byte) {
				if bytes.HasPrefix(b, []byte("* CAPABILITY")) && armed.CompareAndSwap(true, false) {
					close(overflow)
					// Let the pump reach the encoder, which this write holds.
					time.Sleep(50 * time.Millisecond)
				}
			}}
		})

		armed.Store(true)
		got := c.cmd("CAPABILITY")
		if armed.Load() {
			t.Fatalf("the CAPABILITY response was not held back: %q", got)
		}
		for !strings.Contains(got, "[NOTIFICATIONOVERFLOW]") {
			line, err := c.readLine(5 * time.Second)
			if err != nil {
				t.Fatalf("no overflow response after %q: %v", got, err)
			}
			got += line
		}
		if exists := strings.Index(got, "* 42 EXISTS"); exists >= 0 && exists < strings.Index(got, "[NOTIFICATIONOVERFLOW]") {
			t.Fatalf("got %q, want no update before the overflow response", got)
		}
	}
}
