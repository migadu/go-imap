package imapserver_test

import (
	"context"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
	"github.com/migadu/go-imap/imapserver/imapmemserver"
)

// newImplicitNoopTest returns two connections of the same user. The watcher has
// INBOX selected, which holds numMessages messages. The other one has it
// selected as well, so that it can change flags.
func newImplicitNoopTest(t *testing.T, addr string, numMessages int) (watcher, other *notifyTestConn) {
	t.Helper()
	watcher = dialNotifyTest(t, addr)
	t.Cleanup(watcher.close)
	watcher.login(t)
	if resp := watcher.cmd("CREATE INBOX"); !strings.Contains(resp, " OK ") {
		t.Fatalf("CREATE INBOX: %q", resp)
	}
	for i := 0; i < numMessages; i++ {
		watcher.appendMessage(t, "INBOX")
	}
	if resp := watcher.cmd("SELECT INBOX"); !strings.Contains(resp, " OK ") {
		t.Fatalf("SELECT INBOX: %q", resp)
	}

	other = dialNotifyTest(t, addr)
	t.Cleanup(other.close)
	other.login(t)
	if resp := other.cmd("SELECT INBOX"); !strings.Contains(resp, " OK ") {
		t.Fatalf("SELECT INBOX: %q", resp)
	}
	return watcher, other
}

// implicitNoopNotify sends a NOTIFY command which must succeed and returns its
// response.
func implicitNoopNotify(t *testing.T, c *notifyTestConn, cmd string) string {
	t.Helper()
	resp := c.cmd("%s", cmd)
	if !strings.Contains(resp, " OK NOTIFY completed") {
		t.Fatalf("%s: %q", cmd, resp)
	}
	return resp
}

type implicitNoopWatch struct {
	name   string
	notify string
}

// The watches which ask for no message events of the selected mailbox, so that
// the sync point of an ordinary command holds its updates back.
var implicitNoopWatches = []implicitNoopWatch{
	{name: "SelectedOmitted", notify: "NOTIFY SET (PERSONAL (MailboxName))"},
	{name: "SelectedNone", notify: "NOTIFY SET (SELECTED NONE) (PERSONAL (MailboxName))"},
	{name: "NotifyNone", notify: "NOTIFY NONE"},
}

// RFC 5465 section 3.1: "A successful NOTIFY SET command MUST cause the server
// to immediately return any accumulated changes to the currently selected
// mailbox (if any), such as flag changes and new or expunged messages. Thus, a
// successful NOTIFY SET command implies an implicit NOOP command."
//
// The new watch says which events are reported from then on. It says nothing
// about the changes which are pending already: a client that has not been told
// about them never is, as the watch holds them back at every later command.
// NOTIFY NONE does the same, so that the queue it starts to hold back is empty.
func TestNotifyReturnsPendingNewMessage(t *testing.T) {
	for _, tc := range implicitNoopWatches {
		t.Run(tc.name, func(t *testing.T) {
			addr, _, closer := newNotifyTestServer(t)
			defer closer()
			watcher, other := newImplicitNoopTest(t, addr, 0)

			other.appendMessage(t, "INBOX")
			if resp := implicitNoopNotify(t, watcher, tc.notify); !strings.Contains(resp, "* 1 EXISTS\r\n") {
				t.Fatalf("%s: got %q, want the pending EXISTS before the tagged OK", tc.notify, resp)
			}
		})
	}
}

// Flag changes are among the accumulated changes, whether or not the new watch
// has FlagChange.
func TestNotifyReturnsPendingFlagChange(t *testing.T) {
	watches := append(slices.Clip(implicitNoopWatches), implicitNoopWatch{
		name:   "SelectedWithoutFlagChange",
		notify: "NOTIFY SET (SELECTED (MessageNew MessageExpunge))",
	})
	for _, tc := range watches {
		t.Run(tc.name, func(t *testing.T) {
			addr, _, closer := newNotifyTestServer(t)
			defer closer()
			watcher, other := newImplicitNoopTest(t, addr, 1)

			if resp := other.cmd(`STORE 1 +FLAGS (\Seen)`); !strings.Contains(resp, " OK ") {
				t.Fatalf("STORE: %q", resp)
			}
			resp := implicitNoopNotify(t, watcher, tc.notify)
			// The in-memory backend writes flags in lower case.
			if !strings.Contains(resp, "* 1 FETCH (") || !strings.Contains(strings.ToLower(resp), `\seen`) {
				t.Fatalf("%s: got %q, want the pending flag change before the tagged OK", tc.notify, resp)
			}
		})
	}
}

// The implicit NOOP covers what is pending when NOTIFY runs. What arrives
// afterwards is subject to the new watch: held back by an ordinary command, and
// returned by the next NOTIFY command.
func TestNotifyHoldsBackUpdatesAfterImplicitNoop(t *testing.T) {
	for _, tc := range implicitNoopWatches {
		t.Run(tc.name, func(t *testing.T) {
			addr, _, closer := newNotifyTestServer(t)
			defer closer()
			watcher, other := newImplicitNoopTest(t, addr, 0)

			other.appendMessage(t, "INBOX")
			if resp := implicitNoopNotify(t, watcher, tc.notify); !strings.Contains(resp, "* 1 EXISTS\r\n") {
				t.Fatalf("%s: got %q, want the pending EXISTS before the tagged OK", tc.notify, resp)
			}

			other.appendMessage(t, "INBOX")
			if resp := other.cmd(`STORE 1 +FLAGS (\Seen)`); !strings.Contains(resp, " OK ") {
				t.Fatalf("STORE: %q", resp)
			}
			for i := 0; i < 2; i++ {
				resp := watcher.cmd("NOOP")
				if strings.Contains(resp, "EXISTS") || strings.Contains(resp, "FETCH") {
					t.Fatalf("NOOP after %s: got %q, want the updates held back", tc.notify, resp)
				}
			}

			resp := implicitNoopNotify(t, watcher, tc.notify)
			if !strings.Contains(resp, "* 2 EXISTS\r\n") || !strings.Contains(resp, "* 1 FETCH (") {
				t.Fatalf("second %s: got %q, want the updates held back since the first", tc.notify, resp)
			}
			if resp := watcher.cmd("NOOP"); strings.Contains(resp, "EXISTS") || strings.Contains(resp, "FETCH") {
				t.Fatalf("NOOP after the second %s: got %q, want nothing left to report", tc.notify, resp)
			}
		})
	}
}

// A watch with SELECTED but without FlagChange keeps dropping the flag changes
// which arrive after the NOTIFY command that returned the pending ones.
func TestNotifyFiltersFlagChangesAfterImplicitNoop(t *testing.T) {
	addr, _, closer := newNotifyTestServer(t)
	defer closer()
	watcher, other := newImplicitNoopTest(t, addr, 2)

	if resp := other.cmd(`STORE 1 +FLAGS (\Seen)`); !strings.Contains(resp, " OK ") {
		t.Fatalf("STORE: %q", resp)
	}
	const notify = "NOTIFY SET (SELECTED (MessageNew MessageExpunge))"
	if resp := implicitNoopNotify(t, watcher, notify); !strings.Contains(resp, "* 1 FETCH (") {
		t.Fatalf("%s: got %q, want the pending flag change before the tagged OK", notify, resp)
	}

	if resp := other.cmd(`STORE 2 +FLAGS (\Flagged)`); !strings.Contains(resp, " OK ") {
		t.Fatalf("STORE: %q", resp)
	}
	if resp := watcher.cmd("NOOP"); strings.Contains(resp, "FETCH") {
		t.Fatalf("NOOP after %s: got %q, want no flag change", notify, resp)
	}
}

// After a notification overflow the queue of the selected mailbox is over the
// limit of the in-memory backend. A NOTIFY NONE which leaves it there makes the
// next update overflow again, although the client has just asked for nothing.
func TestNotifyNoneAfterOverflowDrainsQueue(t *testing.T) {
	addr, _, closer := newNotifyTestServer(t)
	defer closer()
	watcher, other := newImplicitNoopTest(t, addr, 0)
	implicitNoopNotify(t, watcher, "NOTIFY NONE")

	// One more than the in-memory backend holds back.
	const numMessages = 1025
	for i := 0; i < numMessages; i++ {
		other.appendMessage(t, "INBOX")
	}
	line, err := watcher.readLine(5 * time.Second)
	if err != nil {
		t.Fatalf("no overflow response after %d messages: %v", numMessages, err)
	}
	if !strings.Contains(line, "[NOTIFICATIONOVERFLOW]") {
		t.Fatalf("got %q, want the overflow response", line)
	}

	want := fmt.Sprintf("* %d EXISTS\r\n", numMessages)
	if resp := implicitNoopNotify(t, watcher, "NOTIFY NONE"); !strings.Contains(resp, want) {
		t.Fatalf("NOTIFY NONE after the overflow: got %d lines ending in %q, want the pending %q", strings.Count(resp, "\r\n"), implicitNoopTail(resp, 2), want)
	}

	other.appendMessage(t, "INBOX")
	if line, err := watcher.readLine(300 * time.Millisecond); err == nil {
		t.Fatalf("got %q for one more message, want nothing: the queue was emptied", line)
	}
	if resp := watcher.cmd("NOOP"); strings.Contains(resp, "EXISTS") || strings.Contains(resp, "[NOTIFICATIONOVERFLOW]") {
		t.Fatalf("NOOP after NOTIFY NONE: got %q, want the update held back", resp)
	}
	want = fmt.Sprintf("* %d EXISTS\r\n", numMessages+1)
	if resp := implicitNoopNotify(t, watcher, "NOTIFY NONE"); !strings.Contains(resp, want) {
		t.Fatalf("last NOTIFY NONE: got %q, want %q", resp, want)
	}
}

// implicitNoopTail returns the last n lines of a response.
func implicitNoopTail(resp string, n int) string {
	lines := strings.SplitAfter(resp, "\r\n")
	if len(lines) > n+1 {
		lines = lines[len(lines)-n-1:]
	}
	return strings.Join(lines, "")
}

// implicitNoopModSeqSession reports a fixed HIGHESTMODSEQ for the selected
// mailbox.
type implicitNoopModSeqSession struct {
	imapserver.SessionNotify
	highestModSeq uint64
}

func (s *implicitNoopModSeqSession) HighestModSeq() uint64 { return s.highestModSeq }

// A flag change returned by NOTIFY is an unsolicited FETCH like any other: it
// carries MODSEQ for a CONDSTORE-aware client, and it belongs to the responses
// of the NOTIFY command. RFC 7162 section 6 has the client take the highest
// MODSEQ it saw since the last tagged response, unless a HIGHESTMODSEQ response
// code says otherwise. The server therefore sends that code before the tagged
// OK of NOTIFY when the session has not reported every change up to that
// MODSEQ, and does not carry the MODSEQ over to the next command.
func TestNotifyReturnsPendingFlagChangeWithModSeq(t *testing.T) {
	for _, tc := range []struct {
		name          string
		highestModSeq uint64 // as reported by the session; 0 for none
		wantCode      bool
	}{
		{name: "ChangesStillQueued", highestModSeq: 1, wantCode: true},
		{name: "EveryChangeReported", highestModSeq: 1 << 40, wantCode: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memServer := imapmemserver.New()
			memServer.AddUser(imapmemserver.NewUser("user", "pass"))
			srv := imapserver.New(&imapserver.Options{
				NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
					return &implicitNoopModSeqSession{
						SessionNotify: memServer.NewSession().(imapserver.SessionNotify),
						highestModSeq: tc.highestModSeq,
					}, nil, nil
				},
				Caps: imap.CapSet{
					imap.CapIMAP4rev1: {},
					imap.CapNotify:    {},
					imap.CapCondStore: {},
					imap.CapEnable:    {},
				},
				InsecureAuth: true,
			})
			t.Cleanup(func() { srv.Close() })
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go srv.Serve(ln)

			watcher, other := newImplicitNoopTest(t, ln.Addr().String(), 1)
			// Not the first CONDSTORE enabling command with a mailbox selected
			// when NOTIFY runs: that sends HIGHESTMODSEQ on its own.
			if resp := watcher.cmd("ENABLE CONDSTORE"); !strings.Contains(resp, " OK ") {
				t.Fatalf("ENABLE CONDSTORE: %q", resp)
			}
			if resp := watcher.cmd("NOOP"); len(highestModSeqLines(resp)) != 0 {
				t.Fatalf("NOOP before the flag change: %q", resp)
			}

			if resp := other.cmd(`STORE 1 +FLAGS (\Seen)`); !strings.Contains(resp, " OK ") {
				t.Fatalf("STORE: %q", resp)
			}
			const notify = "NOTIFY SET (SELECTED (MessageNew MessageExpunge))"
			resp := implicitNoopNotify(t, watcher, notify)
			match := regexp.MustCompile(`\* 1 FETCH \([^\r\n]*MODSEQ \((\d+)\)`).FindStringSubmatchIndex(resp)
			if match == nil {
				t.Fatalf("%s: got %q, want the pending flag change with MODSEQ before the tagged OK", notify, resp)
			}
			modSeq, err := strconv.ParseUint(resp[match[2]:match[3]], 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			if modSeq <= 1 {
				t.Fatalf("the flag change has MODSEQ %d, which the test expects to be above 1: %q", modSeq, resp)
			}

			codes := highestModSeqLines(resp)
			if tc.wantCode {
				want := fmt.Sprintf("* OK [HIGHESTMODSEQ %d]", tc.highestModSeq)
				if len(codes) != 1 || !strings.HasPrefix(codes[0], want) || strings.Index(resp, want) < match[0] {
					t.Fatalf("%s: got %q, want %q between MODSEQ (%d) and the tagged OK", notify, resp, want, modSeq)
				}
			} else if len(codes) != 0 {
				t.Fatalf("%s: got %q, want no HIGHESTMODSEQ: the session reported every change", notify, resp)
			}

			// The MODSEQ was accounted for at the tagged OK of NOTIFY.
			if resp := watcher.cmd("NOOP"); len(highestModSeqLines(resp)) != 0 || strings.Contains(resp, "FETCH") {
				t.Fatalf("NOOP after %s: got %q, want nothing left to report", notify, resp)
			}
		})
	}
}

// implicitNoopPoll is what a Session.Poll call was given.
type implicitNoopPoll struct {
	allowExpunge      bool
	expungeAllowed    bool
	fetchAllowed      bool
	flagChangeAllowed bool
}

// implicitNoopRecordSession records the Session.Poll calls once a mailbox is
// selected and answers each with a flag change, as a backend which does not use
// SessionTracker would.
type implicitNoopRecordSession struct {
	imapserver.SessionNotify
	selected atomic.Bool
	mutex    sync.Mutex
	polls    []implicitNoopPoll
}

func (s *implicitNoopRecordSession) Poll(ctx context.Context, w *imapserver.UpdateWriter, allowExpunge bool) error {
	if !s.selected.Load() {
		return nil
	}
	s.mutex.Lock()
	s.polls = append(s.polls, implicitNoopPoll{
		allowExpunge:      allowExpunge,
		expungeAllowed:    w.ExpungeAllowed(),
		fetchAllowed:      w.FetchAllowed(),
		flagChangeAllowed: w.FlagChangeAllowed(),
	})
	s.mutex.Unlock()
	return w.WriteMessageFlags(1, 7, []imap.Flag{imap.FlagSeen}, 0)
}

func (s *implicitNoopRecordSession) takePolls() []implicitNoopPoll {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	polls := s.polls
	s.polls = nil
	return polls
}

// The sync point of a successful NOTIFY is one Session.Poll call which may
// report everything: expunges, and flag changes whatever the new watch says.
// UpdateWriter.FlagChangeAllowed tells the backend so, as it must not count a
// flag change as delivered otherwise.
func TestNotifyImplicitNoopPollsSession(t *testing.T) {
	for _, tc := range []struct {
		name   string
		notify string
		// Whether the sync point of an ordinary command calls Session.Poll
		// under this watch.
		laterPoll bool
	}{
		{name: "SelectedOmitted", notify: "NOTIFY SET (PERSONAL (MailboxName))"},
		{name: "SelectedNone", notify: "NOTIFY SET (SELECTED NONE) (PERSONAL (MailboxName))"},
		{name: "NotifyNone", notify: "NOTIFY NONE"},
		{name: "SelectedWithoutFlagChange", notify: "NOTIFY SET (SELECTED (MessageNew MessageExpunge))", laterPoll: true},
		{name: "SelectedDelayedWithoutFlagChange", notify: "NOTIFY SET (SELECTED-DELAYED (MessageNew MessageExpunge))", laterPoll: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memServer := imapmemserver.New()
			memServer.AddUser(imapmemserver.NewUser("user", "pass"))
			sess := &implicitNoopRecordSession{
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
			for _, cmd := range []string{"CREATE INBOX", "SELECT INBOX"} {
				if resp := c.cmd("%s", cmd); !strings.Contains(resp, " OK ") {
					t.Fatalf("%s: %q", cmd, resp)
				}
			}
			sess.selected.Store(true)

			resp := implicitNoopNotify(t, c, tc.notify)
			want := implicitNoopPoll{allowExpunge: true, expungeAllowed: true, fetchAllowed: true, flagChangeAllowed: true}
			if polls := sess.takePolls(); len(polls) != 1 || polls[0] != want {
				t.Fatalf("%s: got Session.Poll calls %+v, want one with %+v", tc.notify, polls, want)
			}
			if !strings.Contains(resp, "* 1 FETCH (") {
				t.Fatalf("%s: got %q, want the flag change written by Session.Poll", tc.notify, resp)
			}

			// The watch applies to the commands which follow.
			resp = c.cmd("NOOP")
			polls := sess.takePolls()
			if tc.laterPoll {
				want.flagChangeAllowed = false
				if len(polls) != 1 || polls[0] != want {
					t.Fatalf("NOOP after %s: got Session.Poll calls %+v, want one with %+v", tc.notify, polls, want)
				}
			} else if len(polls) != 0 {
				t.Fatalf("NOOP after %s: got Session.Poll calls %+v, want none", tc.notify, polls)
			}
			if strings.Contains(resp, "FETCH") {
				t.Fatalf("NOOP after %s: got %q, want no flag change", tc.notify, resp)
			}
		})
	}
}
