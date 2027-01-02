package imapserver_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
	"github.com/migadu/go-imap/imapserver/imapmemserver"
)

// inFlightOverflowNotice is the text of the response which inFlightSession
// writes ahead of the overflow response.
const inFlightOverflowNotice = "Overflow ahead"

// inFlightSession writes an ordinary response when asked to and declares a
// notification overflow right after it. It has an update pending for the next
// Poll. The commands under test complete without writing anything but their
// tagged OK.
type inFlightSession struct {
	imapserver.SessionNotify
	overflow chan struct{}
	pending  atomic.Bool
}

func (s *inFlightSession) NotifyPoll(ctx context.Context, w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	select {
	case <-s.overflow:
		if err := w.WriteOK(inFlightOverflowNotice); err != nil {
			return err
		}
		return w.WriteNotificationOverflow()
	case <-stop:
	case <-ctx.Done():
	}
	return nil
}

func (s *inFlightSession) Poll(ctx context.Context, w *imapserver.UpdateWriter, allowExpunge bool) error {
	if s.pending.CompareAndSwap(true, false) {
		return w.WriteNumMessages(42)
	}
	return nil
}

func (s *inFlightSession) Append(ctx context.Context, mailbox string, r imap.LiteralReader, options *imap.AppendOptions) (*imap.AppendData, error) {
	_, err := io.Copy(io.Discard, r)
	return nil, err
}

func (s *inFlightSession) AppendCatenate(ctx context.Context, mailbox string, parts imapserver.CatenateReader, options *imap.AppendOptions) (*imap.AppendData, error) {
	for {
		if _, err := parts.Next(); err == io.EOF {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
	}
}

func (s *inFlightSession) Copy(ctx context.Context, numSet imap.NumSet, dest string) (*imap.CopyData, error) {
	return nil, nil
}

// Store completes like a conditional STORE which left a message untouched: an
// error of type OK.
func (s *inFlightSession) Store(ctx context.Context, w *imapserver.FetchWriter, numSet imap.NumSet, flags *imap.StoreFlags, options *imap.StoreOptions) error {
	return &imap.Error{
		Type: imap.StatusResponseTypeOK,
		Code: imap.ModifiedResponseCode(numSet),
		Text: "Conditional STORE failed",
	}
}

// inFlightConn sends the response which precedes the overflow, but only returns
// to its writer once the next command has been received and had time to run up
// to its tagged response. The writer holds the response encoder meanwhile.
type inFlightConn struct {
	net.Conn
	holding  atomic.Bool
	timedOut atomic.Bool
	received chan struct{}
}

func (c *inFlightConn) Write(b []byte) (int, error) {
	if !bytes.Contains(b, []byte(inFlightOverflowNotice)) {
		return c.Conn.Write(b)
	}
	// Set this first: the client can answer before Write returns.
	c.holding.Store(true)
	n, err := c.Conn.Write(b)
	select {
	case <-c.received:
		time.Sleep(50 * time.Millisecond)
	case <-time.After(5 * time.Second):
		c.timedOut.Store(true)
	}
	return n, err
}

func (c *inFlightConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && c.holding.CompareAndSwap(true, false) {
		close(c.received)
	}
	return n, err
}

type inFlightListener struct {
	net.Listener
	conns chan *inFlightConn
}

func (ln inFlightListener) Accept() (net.Conn, error) {
	conn, err := ln.Listener.Accept()
	if err != nil {
		return nil, err
	}
	c := &inFlightConn{Conn: conn, received: make(chan struct{})}
	ln.conns <- c
	return c, nil
}

// After a notification overflow every command reports the pending updates at
// its end, as before NOTIFY was used (see
// UpdateWriter.WriteNotificationOverflow). That includes the command which is
// running when the overflow is declared: a client that reads the overflow
// response and then the tagged OK takes its view of the mailbox for current.
//
// The command is sent while the pump holds the response encoder for the
// response ahead of the overflow. It finds the updates still held back and
// waits for the encoder to write its tagged OK. The pump takes the encoder
// again for the overflow response as soon as it has released it, which
// normally is before the command gets it.
//
// The commands are the ones which write their tagged OK in different places.
func TestNotifyOverflowReportsUpdatesToCommandInFlight(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  string
	}{
		{name: "Noop", cmd: "NOOP"},
		{name: "StoreModified", cmd: `STORE 1 +FLAGS (\Seen)`},
		{name: "Append", cmd: "APPEND INBOX {5+}\r\nhello"},
		{name: "AppendCatenate", cmd: "APPEND INBOX CATENATE (TEXT {5+}\r\nhello)"},
		{name: "Copy", cmd: "COPY 1 Other"},
		{name: "UIDCopy", cmd: "UID COPY 1 Other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const iterations = 5
			overtaken := 0
			for i := 0; i < iterations; i++ {
				if overflowBeforeTaggedOK(t, tc.cmd) {
					overtaken++
				}
			}
			t.Logf("the overflow response preceded the tagged OK in %d of %d iterations", overtaken, iterations)
		})
	}
}

// overflowBeforeTaggedOK has an overflow declared while the given command is
// in flight and reports whether the overflow response preceded the tagged OK
// of that command. It fails the test if the pending update is missing then.
func overflowBeforeTaggedOK(t *testing.T, cmd string) bool {
	memServer := imapmemserver.New()
	memServer.AddUser(imapmemserver.NewUser("user", "pass"))
	sess := &inFlightSession{
		SessionNotify: memServer.NewSession().(imapserver.SessionNotify),
		overflow:      make(chan struct{}),
	}
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return sess, nil, nil
		},
		Caps: imap.CapSet{
			imap.CapIMAP4rev1:   {},
			imap.CapNotify:      {},
			imap.CapLiteralPlus: {},
			imap.CapCatenate:    {},
		},
		InsecureAuth: true,
	})
	defer srv.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := make(chan *inFlightConn, 1)
	go srv.Serve(inFlightListener{ln, conns})

	c := dialNotifyTest(t, ln.Addr().String())
	defer c.close()
	var conn *inFlightConn
	select {
	case conn = <-conns:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection was not accepted")
	}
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
	line, err := c.readLine(5 * time.Second)
	if err != nil || !strings.Contains(line, inFlightOverflowNotice) {
		t.Fatalf("got %q (%v), want the response ahead of the overflow", line, err)
	}
	got := c.cmd("%s", cmd)
	if !strings.Contains(got, fmt.Sprintf("T%d OK ", c.tag)) {
		t.Fatalf("%q: %q", cmd, got)
	}

	// Otherwise the command didn't run while the encoder was held.
	select {
	case <-conn.received:
	default:
		t.Fatal("the response ahead of the overflow was not held back")
	}
	if conn.timedOut.Load() {
		t.Fatal("the command arrived too late")
	}

	if response := strings.Index(got, "[NOTIFICATIONOVERFLOW]"); response >= 0 {
		if exists := strings.Index(got, "* 42 EXISTS"); exists < response {
			t.Fatalf("%q: got %q, want the pending EXISTS between the overflow response and the tagged OK", cmd, got)
		}
		return true
	}
	// The command got the encoder first, so it completed before the overflow
	// and had nothing to report.
	line, err = c.readLine(5 * time.Second)
	if err != nil || !strings.Contains(line, "[NOTIFICATIONOVERFLOW]") {
		t.Fatalf("%q: got %q (%v) after %q, want the overflow response", cmd, line, err, got)
	}
	return false
}
