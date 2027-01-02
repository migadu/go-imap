package imapserver_test

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
	"github.com/migadu/go-imap/imapserver/imapmemserver"
)

// repeatedOverflowLimit is the number of Session.Poll calls after which
// repeatedOverflowSession stops declaring overflows. It only matters on a
// server which runs the sync point again after every overflow: the command
// completes there too, and the test reports the number of calls.
const repeatedOverflowLimit = 20

// repeatedOverflowSession declares a notification overflow from every
// Session.Poll call once it is armed. A backend is to declare one per watch,
// so this is one which gets it wrong. A command must complete all the same.
type repeatedOverflowSession struct {
	imapserver.SessionNotify
	armed atomic.Bool
	polls atomic.Int32 // Poll calls since it was armed
}

func (s *repeatedOverflowSession) Poll(ctx context.Context, w *imapserver.UpdateWriter, allowExpunge bool) error {
	if !s.armed.Load() {
		return nil
	}
	if s.polls.Add(1) > repeatedOverflowLimit {
		return nil
	}
	return w.WriteNotificationOverflow()
}

// A command runs its sync point again when a notification overflow was
// declared since it started, so that the updates which the overflow releases
// precede the tagged OK. Once is enough: the first overflow ends the filter for
// the rest of the command, so the second pass is not subject to it, and a
// further overflow releases nothing. A backend which keeps declaring overflows
// must not keep the command from completing.
func TestNotifyOverflowSyncPointRunsAgainOnce(t *testing.T) {
	memServer := imapmemserver.New()
	memServer.AddUser(imapmemserver.NewUser("user", "pass"))
	sess := &repeatedOverflowSession{
		SessionNotify: memServer.NewSession().(imapserver.SessionNotify),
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
	// The watch has message events for the selected mailbox, so the sync point
	// of NOOP calls Session.Poll.
	for _, cmd := range []string{"CREATE INBOX", "SELECT INBOX", "NOTIFY SET (SELECTED (MessageNew MessageExpunge))"} {
		if resp := c.cmd("%s", cmd); !strings.Contains(resp, " OK ") {
			t.Fatalf("%s: %q", cmd, resp)
		}
	}

	sess.armed.Store(true)
	got := c.cmd("NOOP")
	if !strings.Contains(got, fmt.Sprintf("T%d OK ", c.tag)) {
		t.Fatalf("NOOP: %q", got)
	}
	overflows := strings.Count(got, "[NOTIFICATIONOVERFLOW]")
	if polls := sess.polls.Load(); polls != 2 || overflows != 2 {
		t.Fatalf("NOOP: Session.Poll was called %d times and declared %d overflows, want 2 of each: the sync point runs again once", polls, overflows)
	}
}
