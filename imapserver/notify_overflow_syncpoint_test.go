package imapserver_test

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
	"github.com/migadu/go-imap/imapserver/imapmemserver"
)

// syncPointOverflowSession has a flag change pending and keeps it while the
// client's watch leaves flag changes out, like a backend which does not drop
// them. The Poll call that finds the change held back has the pump declare a
// notification overflow and only returns once the response is written.
type syncPointOverflowSession struct {
	imapserver.SessionNotify
	pending   atomic.Bool   // a flag change is waiting to be reported
	polls     atomic.Int32  // Poll calls so far
	triggered atomic.Bool   // trigger is closed
	trigger   chan struct{} // closed to have NotifyPoll declare the overflow
	declared  chan struct{} // closed once the overflow response is written
	timedOut  atomic.Bool   // Poll gave up waiting for the overflow
}

func (s *syncPointOverflowSession) NotifyPoll(ctx context.Context, w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	select {
	case <-s.trigger:
		err := w.WriteNotificationOverflow()
		close(s.declared)
		return err
	case <-stop:
	case <-ctx.Done():
	}
	return nil
}

func (s *syncPointOverflowSession) Poll(ctx context.Context, w *imapserver.UpdateWriter, allowExpunge bool) error {
	s.polls.Add(1)
	if !s.pending.Load() {
		return nil
	}
	if w.FlagChangeAllowed() {
		s.pending.Store(false)
		return w.WriteMessageFlags(1, 1, []imap.Flag{imap.FlagSeen}, 0)
	}
	// The watch leaves flag changes out, so this one stays pending. The overflow
	// is declared before this call returns.
	if s.triggered.CompareAndSwap(false, true) {
		close(s.trigger)
	}
	select {
	case <-s.declared:
	case <-time.After(5 * time.Second):
		s.timedOut.Store(true)
	}
	return nil
}

// After a notification overflow every command reports the pending updates at
// its end, as before NOTIFY was used (see
// UpdateWriter.WriteNotificationOverflow). A client that reads the overflow
// response and then a tagged OK takes its view of the mailbox for current.
//
// Here the overflow is declared while the command is inside its sync point:
// Session.Poll has found an update which the watch holds back, and the overflow
// response is on the wire before it returns. The tagged OK would follow with
// nothing in between, so the sync point has to run a second time, now without
// the watch.
//
// Nothing is stalled and nothing is timed: Session.Poll waits for the overflow
// response itself.
func TestNotifyOverflowDuringSyncPoint(t *testing.T) {
	for _, tc := range []struct {
		name   string
		notify string
		cmd    string
	}{
		// The sync point calls Session.Poll, as the watch has message events for
		// the selected mailbox, and drops flag changes.
		{name: "Noop", notify: "NOTIFY SET (SELECTED (MessageNew MessageExpunge))", cmd: "NOOP"},
		// EXPUNGE calls Session.Poll under a watch which holds everything back.
		{name: "Expunge", notify: "NOTIFY NONE", cmd: "EXPUNGE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memServer := imapmemserver.New()
			memServer.AddUser(imapmemserver.NewUser("user", "pass"))
			sess := &syncPointOverflowSession{
				SessionNotify: memServer.NewSession().(imapserver.SessionNotify),
				trigger:       make(chan struct{}),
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
			if resp := c.cmd("CREATE INBOX"); !strings.Contains(resp, " OK ") {
				t.Fatalf("CREATE INBOX: %q", resp)
			}
			// The message the flag change is for.
			c.appendMessage(t, "INBOX")
			for _, cmd := range []string{"SELECT INBOX", tc.notify} {
				if resp := c.cmd("%s", cmd); !strings.Contains(resp, " OK ") {
					t.Fatalf("%s: %q", cmd, resp)
				}
			}

			sess.pending.Store(true)
			sess.polls.Store(0)
			got := c.cmd("%s", tc.cmd)
			if sess.timedOut.Load() {
				t.Fatalf("%s: the overflow was not declared while Session.Poll was running: %q", tc.cmd, got)
			}
			if !strings.Contains(got, fmt.Sprintf("T%d OK ", c.tag)) {
				t.Fatalf("%s: %q", tc.cmd, got)
			}
			overflow := strings.Index(got, "[NOTIFICATIONOVERFLOW]")
			if overflow < 0 {
				t.Fatalf("%s: got %q, want the overflow response before the tagged OK", tc.cmd, got)
			}
			if fetch := strings.Index(got, "* 1 FETCH ("); fetch < overflow {
				t.Fatalf("%s: got %q, want the pending flag change between the overflow response and the tagged OK", tc.cmd, got)
			}
			if polls := sess.polls.Load(); polls != 2 {
				t.Errorf("%s: Session.Poll was called %d times, want 2: under the watch and after the overflow", tc.cmd, polls)
			}
		})
	}
}
