package imapserver_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

// secondPassPoll is what a Session.Poll call was given.
type secondPassPoll struct {
	allowExpunge   bool
	expungeAllowed bool // w.ExpungeAllowed()
}

// secondPassSession declares a notification overflow from its first
// Session.Poll call once it is armed, so that the sync point of the command in
// progress runs a second time, and returns secondErr from its second call. It
// records what every call was given. Its NotifyPoll writes nothing, so the
// responses on the connection are the library's and the ones of Poll.
type secondPassSession struct {
	imapserver.SessionNotify
	secondErr error // what the second Poll call returns; set before arming
	armed     atomic.Bool
	mutex     sync.Mutex
	polls     []secondPassPoll // Poll calls since it was armed
}

func (s *secondPassSession) NotifyPoll(ctx context.Context, w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	select {
	case <-stop:
	case <-ctx.Done():
	}
	return nil
}

func (s *secondPassSession) Poll(ctx context.Context, w *imapserver.UpdateWriter, allowExpunge bool) error {
	if !s.armed.Load() {
		return nil
	}
	s.mutex.Lock()
	s.polls = append(s.polls, secondPassPoll{
		allowExpunge:   allowExpunge,
		expungeAllowed: w.ExpungeAllowed(),
	})
	n := len(s.polls)
	s.mutex.Unlock()
	switch n {
	case 1:
		return w.WriteNotificationOverflow()
	case 2:
		return s.secondErr
	}
	return nil
}

// recorded returns the Poll calls made since the session was armed.
func (s *secondPassSession) recorded() []secondPassPoll {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return append([]secondPassPoll(nil), s.polls...)
}

// newSecondPassTest starts a server whose one session is sess. The connection
// it returns has selected INBOX, which holds one message, and has sent the
// setup commands.
func newSecondPassTest(t *testing.T, sess *secondPassSession, setup ...string) *notifyTestConn {
	t.Helper()
	memServer := imapmemserver.New()
	memServer.AddUser(imapmemserver.NewUser("user", "pass"))
	sess.SessionNotify = memServer.NewSession().(imapserver.SessionNotify)
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return sess, nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapNotify: {}},
		InsecureAuth: true,
	})
	t.Cleanup(func() { srv.Close() })
	ln := mustListen(t)
	go srv.Serve(ln)

	c := dialNotifyTest(t, ln.Addr().String())
	t.Cleanup(c.close)
	c.login(t)
	if resp := c.cmd("CREATE INBOX"); !strings.Contains(resp, " OK ") {
		t.Fatalf("CREATE INBOX: %q", resp)
	}
	c.appendMessage(t, "INBOX")
	for _, cmd := range append([]string{"SELECT INBOX"}, setup...) {
		if resp := c.cmd("%s", cmd); !strings.Contains(resp, " OK ") {
			t.Fatalf("%s: %q", cmd, resp)
		}
	}
	return c
}

// The second pass of a sync point is made for the same command as the first.
// FETCH, STORE and SEARCH name messages by sequence number, so no EXPUNGE may
// be sent while one of them is in progress (RFC 3501 section 5.5). An overflow
// does not change that: the second Session.Poll call must be told so like the
// first, or an expunge among the updates which the overflow releases would
// renumber the messages under the command. NOOP allows expunges at both passes.
func TestNotifyOverflowSyncPointSecondPassKeepsCommand(t *testing.T) {
	for _, tc := range []struct {
		cmd          string
		allowExpunge bool
	}{
		{cmd: "FETCH 1 (UID)"},
		{cmd: `STORE 1 +FLAGS (\Seen)`},
		{cmd: "SEARCH ALL"},
		{cmd: "NOOP", allowExpunge: true},
	} {
		t.Run(strings.Fields(tc.cmd)[0], func(t *testing.T) {
			sess := &secondPassSession{}
			// The watch has message events for the selected mailbox, so the sync
			// point of the command calls Session.Poll.
			c := newSecondPassTest(t, sess, "NOTIFY SET (SELECTED (MessageNew MessageExpunge))")

			sess.armed.Store(true)
			got := c.cmd("%s", tc.cmd)
			if !strings.Contains(got, fmt.Sprintf("T%d OK ", c.tag)) || strings.Count(got, "[NOTIFICATIONOVERFLOW]") != 1 {
				t.Fatalf("%s: got %q, want one overflow response and the tagged OK", tc.cmd, got)
			}
			want := secondPassPoll{allowExpunge: tc.allowExpunge, expungeAllowed: tc.allowExpunge}
			if polls := sess.recorded(); len(polls) != 2 || polls[0] != want || polls[1] != want {
				t.Fatalf("%s: got Session.Poll calls %+v, want two with %+v", tc.cmd, polls, want)
			}
		})
	}
}

// An error of the second pass ends the command, like one of the first. Here
// the backend finds at the second pass that the session is over. The client
// reads the overflow response and the BYE, and no tagged OK: the connection
// ends there.
func TestNotifyOverflowSyncPointSecondPassBye(t *testing.T) {
	sess := &secondPassSession{
		secondErr: &imap.Error{Type: imap.StatusResponseTypeBye, Text: "Mailbox is gone"},
	}
	c := newSecondPassTest(t, sess, "NOTIFY SET (SELECTED (MessageNew MessageExpunge))")

	// The lines are read one by one, up to the end of the connection: c.cmd
	// waits for a tagged response.
	sess.armed.Store(true)
	c.tag++
	tag := fmt.Sprintf("T%d", c.tag)
	c.write(tag + " NOOP\r\n")
	var (
		got string
		err error
	)
	for {
		var line string
		line, err = c.readLine(5 * time.Second)
		got += line
		if err != nil || strings.HasPrefix(line, tag+" ") {
			break
		}
	}
	// A tagged response, which must not come, ends the loop without an error.
	want := "* OK [NOTIFICATIONOVERFLOW] Notifications disabled\r\n* BYE Mailbox is gone\r\n"
	if got != want || !errors.Is(err, io.EOF) {
		t.Fatalf("NOOP: got %q (%v), want %q and the end of the connection", got, err, want)
	}
	if polls := sess.recorded(); len(polls) != 2 {
		t.Fatalf("NOOP: got Session.Poll calls %+v, want two", polls)
	}
}

// The sync point of NOTIFY runs again like that of any other command, and an
// error of its second pass is the answer to the command: here a tagged NO. No
// response encoder is left held on that path. It was released for the second
// pass, and the command which follows needs it for its own tagged OK.
func TestNotifyOverflowSyncPointSecondPassFailsNotify(t *testing.T) {
	sess := &secondPassSession{
		secondErr: &imap.Error{Type: imap.StatusResponseTypeNo, Text: "Sync point failed"},
	}
	c := newSecondPassTest(t, sess)

	const notify = "NOTIFY SET (SELECTED (MessageNew MessageExpunge))"
	sess.armed.Store(true)
	got := c.cmd("%s", notify)
	want := fmt.Sprintf("* OK [NOTIFICATIONOVERFLOW] Notifications disabled\r\nT%d NO Sync point failed\r\n", c.tag)
	if got != want {
		t.Fatalf("%s: got %q, want %q", notify, got, want)
	}
	// The sync point of NOTIFY may report everything, at both passes.
	wantPoll := secondPassPoll{allowExpunge: true, expungeAllowed: true}
	if polls := sess.recorded(); len(polls) != 2 || polls[0] != wantPoll || polls[1] != wantPoll {
		t.Fatalf("%s: got Session.Poll calls %+v, want two with %+v", notify, polls, wantPoll)
	}

	got = c.cmd("NOOP")
	if want := fmt.Sprintf("T%d OK NOOP completed\r\n", c.tag); got != want {
		t.Fatalf("NOOP after %s: got %q, want %q", notify, got, want)
	}
}
