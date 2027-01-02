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

// failingSyncPointSession fails the next Session.Poll call when told to, and
// keeps track of its NotifyPoll calls.
type failingSyncPointSession struct {
	imapserver.SessionNotify
	failPoll atomic.Bool
	watches  atomic.Int32  // watches accepted by SetNotify
	running  atomic.Int32  // NotifyPoll calls in progress
	starts   atomic.Int32  // NotifyPoll calls started so far, ended ones included
	started  chan struct{} // receives a value when a NotifyPoll call starts
}

func (s *failingSyncPointSession) SetNotify(ctx context.Context, options *imap.NotifyOptions, w *imapserver.UpdateWriter) error {
	if err := s.SessionNotify.SetNotify(ctx, options, w); err != nil {
		return err
	}
	s.watches.Add(1)
	return nil
}

func (s *failingSyncPointSession) NotifyPoll(ctx context.Context, w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	s.running.Add(1)
	defer s.running.Add(-1)
	s.starts.Add(1)
	s.started <- struct{}{}
	select {
	case <-stop:
	case <-ctx.Done():
	}
	return nil
}

func (s *failingSyncPointSession) Poll(ctx context.Context, w *imapserver.UpdateWriter, allowExpunge bool) error {
	if s.failPoll.CompareAndSwap(true, false) {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Text: "Sync point failed"}
	}
	return nil
}

// waitStarted waits for the next NotifyPoll call to start. It then checks that
// total calls were started since the session began, and that one call is in
// progress.
//
// The library starts NotifyPoll on a goroutine of its own, so a call too many
// need not have begun when the expected one has. Two commands are therefore
// completed on c before the calls are counted. The goroutine of a further call
// exists by the time the NOTIFY command is answered, and the two round trips
// give it the time to get to NotifyPoll.
func (s *failingSyncPointSession) waitStarted(t *testing.T, c *notifyTestConn, after string, total int32) {
	t.Helper()
	select {
	case <-s.started:
	case <-time.After(5 * time.Second):
		t.Fatalf("no NotifyPoll call was started after %s", after)
	}
	for i := 0; i < 2; i++ {
		if resp := c.cmd("NOOP"); !strings.Contains(resp, " OK ") {
			t.Fatalf("NOOP after %s: %q", after, resp)
		}
	}
	if starts, running := s.starts.Load(), s.running.Load(); starts != total || running != 1 {
		t.Fatalf("after %s: %d NotifyPoll calls were started in all and %d are in progress, want %d and 1", after, starts, running, total)
	}
}

// The sync point of NOTIFY runs once the backend has accepted the new watch,
// and the pump for that watch is only started after it. When the sync point
// fails, the command is answered with NO, but the backend has the watch all
// the same: without a NotifyPoll call nothing delivers its events or bounds
// its queue. So the pump must be started on that path too, once, and it must
// be the one the library stops for the next NOTIFY command.
//
// The session counts every NotifyPoll call, and a call only returns when the
// library stops it. After the NOTIFY whose sync point failed, one call was
// started and it is in progress. After the NOTIFY which follows, two were
// started in all and one is in progress, so the library has stopped the first:
// it had kept track of it. A pump started twice on the failing path, or not at
// all, changes the first pair of numbers. One the library had lost track of
// would still be running and change the second.
func TestNotifySyncPointErrorLeavesPumpRunning(t *testing.T) {
	memServer := imapmemserver.New()
	memServer.AddUser(imapmemserver.NewUser("user", "pass"))
	sess := &failingSyncPointSession{
		SessionNotify: memServer.NewSession().(imapserver.SessionNotify),
		started:       make(chan struct{}, 16),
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

	// The watch has message events for the selected mailbox, so the sync point
	// of NOTIFY calls Session.Poll.
	const notify = "NOTIFY SET (SELECTED (MessageNew MessageExpunge))"
	sess.failPoll.Store(true)
	resp := c.cmd("%s", notify)
	if want := fmt.Sprintf("T%d NO Sync point failed\r\n", c.tag); resp != want {
		t.Fatalf("%s: got %q, want %q", notify, resp, want)
	}
	if sess.failPoll.Load() || sess.watches.Load() != 1 {
		t.Fatalf("%s: the sync point did not run after the backend accepted the watch", notify)
	}
	sess.waitStarted(t, c, "the NOTIFY whose sync point failed", 1)

	// The next NOTIFY stops the pump it finds and starts one for its own
	// watch. A pump the library had lost track of would still be running.
	if resp := c.cmd("NOTIFY NONE"); !strings.Contains(resp, " OK ") {
		t.Fatalf("NOTIFY NONE: %q", resp)
	}
	sess.waitStarted(t, c, "the next NOTIFY", 2)
}
