package imapserver_test

import (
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

// earlyOverflowSession declares a notification overflow as soon as the pump of
// a new watch starts, like a backend that checks its bound on entry to
// NotifyPoll. The sync point of the NOTIFY command gives that pump time to do
// so, if one is running by then.
type earlyOverflowSession struct {
	imapserver.SessionNotify
	armed    atomic.Bool   // the next watch overflows
	overflow atomic.Bool   // the next NotifyPoll declares the overflow
	syncing  atomic.Bool   // the next Poll belongs to the NOTIFY command
	declared chan struct{} // closed once the overflow response is written
}

func (s *earlyOverflowSession) SetNotify(ctx context.Context, options *imap.NotifyOptions, w *imapserver.UpdateWriter) error {
	if err := s.SessionNotify.SetNotify(ctx, options, w); err != nil {
		return err
	}
	if s.armed.CompareAndSwap(true, false) {
		s.overflow.Store(true)
		s.syncing.Store(true)
	}
	return nil
}

func (s *earlyOverflowSession) NotifyPoll(ctx context.Context, w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	if s.overflow.CompareAndSwap(true, false) {
		err := w.WriteNotificationOverflow()
		close(s.declared)
		return err
	}
	select {
	case <-stop:
	case <-ctx.Done():
	}
	return nil
}

func (s *earlyOverflowSession) Poll(ctx context.Context, w *imapserver.UpdateWriter, allowExpunge bool) error {
	if s.syncing.CompareAndSwap(true, false) {
		select {
		case <-s.declared:
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil
}

// An overflow ends the watch it is declared for (RFC 5465 section 5.8), and a
// successful NOTIFY lasts until the next NOTIFY command (section 3.1). The
// client can only tell which of the two came last by their order: an overflow
// of the new watch that is sent before the tagged OK of the NOTIFY command
// leaves it believing that the watch is in force.
func TestNotifyOverflowFollowsNotifyOK(t *testing.T) {
	memServer := imapmemserver.New()
	memServer.AddUser(imapmemserver.NewUser("user", "pass"))
	sess := &earlyOverflowSession{
		SessionNotify: memServer.NewSession().(imapserver.SessionNotify),
		declared:      make(chan struct{}),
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
	go srv.Serve(ln)

	c := dialNotifyTest(t, ln.Addr().String())
	t.Cleanup(c.close)
	c.login(t)
	for _, cmd := range []string{"CREATE INBOX", "SELECT INBOX"} {
		if resp := c.cmd("%s", cmd); !strings.Contains(resp, " OK ") {
			t.Fatalf("%s: %q", cmd, resp)
		}
	}

	sess.armed.Store(true)
	// The watch has message events for the selected mailbox, so the sync point
	// of NOTIFY calls Session.Poll.
	resp := c.cmd("NOTIFY SET (SELECTED (MessageNew MessageExpunge))")
	if !strings.Contains(resp, " OK NOTIFY completed") {
		t.Fatalf("NOTIFY SET: %q", resp)
	}
	if strings.Contains(resp, "[NOTIFICATIONOVERFLOW]") {
		t.Fatalf("got %q, want the tagged OK of NOTIFY before the overflow of the watch it installed", resp)
	}
	line, err := c.readLine(5 * time.Second)
	if err != nil {
		t.Fatalf("no overflow response after %q: %v", resp, err)
	}
	if !strings.Contains(line, "[NOTIFICATIONOVERFLOW]") {
		t.Fatalf("got %q after %q, want the overflow response", line, resp)
	}
}
