package imapserver_test

import (
	"bytes"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A watch for new and expunged messages of the selected mailbox which leaves
// flag changes out has its queued flag updates thrown away by the in-memory
// backend. These tests pin the other side: a watch which asks for FlagChange is
// owed every flag change, and until the client has them they count towards the
// limit of 1024 queued updates like anything else.

// requestedFlagChangeWatches report the flag changes of the selected mailbox
// along with its new and expunged messages. The second group is there for
// limitGuard.sync, and for a notification to hold the server in.
var requestedFlagChangeWatches = []struct {
	name   string
	notify string
}{
	{name: "Selected", notify: "NOTIFY SET (SELECTED (MessageNew MessageExpunge FlagChange)) (PERSONAL (MailboxName))"},
	{name: "SelectedDelayed", notify: "NOTIFY SET (SELECTED-DELAYED (MessageNew MessageExpunge FlagChange)) (PERSONAL (MailboxName))"},
}

// notifyWriteStall holds back one write of the server: the first one after arm
// which contains pattern. Its hook sees the writes of every connection.
type notifyWriteStall struct {
	pattern  string
	armed    atomic.Bool
	timedOut atomic.Bool
	stalled  chan struct{}
	resumed  chan struct{}
}

func newNotifyWriteStall(pattern string) *notifyWriteStall {
	return &notifyWriteStall{
		pattern: pattern,
		stalled: make(chan struct{}),
		resumed: make(chan struct{}),
	}
}

func (s *notifyWriteStall) hook(b []byte) {
	if !bytes.Contains(b, []byte(s.pattern)) || !s.armed.CompareAndSwap(true, false) {
		return
	}
	close(s.stalled)
	select {
	case <-s.resumed:
	case <-time.After(10 * time.Second):
		s.timedOut.Store(true)
	}
}

func (s *notifyWriteStall) arm() {
	s.armed.Store(true)
}

// wait returns once the server is in the write to hold back.
func (s *notifyWriteStall) wait(t *testing.T) {
	t.Helper()
	select {
	case <-s.stalled:
	case <-time.After(10 * time.Second):
		t.Fatalf("the server never wrote %q", s.pattern)
	}
}

// resume lets the write go ahead. Everything which was to happen meanwhile
// must have happened by now.
func (s *notifyWriteStall) resume(t *testing.T) {
	t.Helper()
	close(s.resumed)
	if s.timedOut.Load() {
		t.Fatalf("the write of %q was not held back for long enough", s.pattern)
	}
}

// isSeenFlagChange reports whether line is the response for a flag change of
// the given message which leaves it with \Seen.
func isSeenFlagChange(line string, seqNum int) bool {
	// The in-memory backend writes flags in lower case.
	return strings.HasPrefix(line, fmt.Sprintf("* %d FETCH (", seqNum)) && strings.Contains(strings.ToLower(line), `\seen`)
}

// One STORE by another session completes while the server is writing the
// notification for another event. The write is held until then, so the server
// next looks at the queue with the flag update of every message in it, and
// before it has seen the flag event.
//
// The client asked for these flag changes. 1024 of them are the most the
// backend holds: they stay queued, and each is notified, in order. 1025 are one
// too many: the watch ends with an overflow, and the next command returns them
// all. Either way none is lost.
func TestNotifyRequestedBulkStoreBehindOtherEvent(t *testing.T) {
	for _, watch := range requestedFlagChangeWatches {
		for _, tc := range []struct {
			name     string
			messages int // changed by the STORE
			overflow bool
		}{
			{name: "AtLimit", messages: 1024},
			{name: "OverLimit", messages: 1025, overflow: true},
		} {
			t.Run(watch.name+"/"+tc.name, func(t *testing.T) {
				stall := newNotifyWriteStall("* LIST ")
				addr := newBulkStoreTest(t, stall.hook)

				watcher := bulkStoreDial(t, addr, true)
				implicitNoopNotify(t, watcher, watch.notify)
				storer := bulkStoreDial(t, addr, true)
				// The third connection has no mailbox selected, so the watcher
				// is the only one to be sent anything for its commands.
				third := bulkStoreDial(t, addr, false)

				stall.arm()
				if resp := third.cmd("CREATE Other"); !strings.Contains(resp, " OK ") {
					t.Fatalf("CREATE failed: %q", resp)
				}
				stall.wait(t)
				if resp := storer.cmd(`STORE 1:%d +FLAGS.SILENT (\Seen)`, tc.messages); !strings.Contains(resp, " OK ") {
					t.Fatalf("STORE failed: %q", resp)
				}
				stall.resume(t)

				line, err := watcher.readLine(10 * time.Second)
				if err != nil || !strings.HasPrefix(line, "* LIST ") || !strings.Contains(line, "Other") {
					t.Fatalf("got %q (%v), want the LIST response for Other", line, err)
				}

				// A second mailbox, created once the STORE is done. With the
				// watch in place it is notified behind the flag changes. After
				// an overflow it is not notified at all.
				if resp := third.cmd("CREATE Last"); !strings.Contains(resp, " OK ") {
					t.Fatalf("CREATE failed: %q", resp)
				}

				if !tc.overflow {
					for seqNum := 1; seqNum <= tc.messages; seqNum++ {
						line, err := watcher.readLine(10 * time.Second)
						if err != nil || !isSeenFlagChange(line, seqNum) {
							t.Fatalf("got %q (%v), want the flag change of message %d", line, err, seqNum)
						}
					}
					line, err := watcher.readLine(10 * time.Second)
					if err != nil || !strings.HasPrefix(line, "* LIST ") || !strings.Contains(line, "Last") {
						t.Fatalf("got %q (%v) after the %d flag changes, want the LIST response for Last", line, err, tc.messages)
					}
					if resp := watcher.cmd("NOOP"); strings.Count(resp, "\r\n") != 1 {
						t.Errorf("NOOP reported %q, want only its completion", limitGuardHead(resp))
					}
					return
				}

				line, err = watcher.readLine(10 * time.Second)
				if err != nil || !strings.Contains(line, "[NOTIFICATIONOVERFLOW]") {
					t.Fatalf("got %q (%v) with %d flag changes queued, want the overflow response", line, err, tc.messages)
				}
				lines := strings.SplitAfter(watcher.cmd("NOOP"), "\r\n")
				// The flag changes, the completion, and the empty rest.
				if len(lines) != tc.messages+2 {
					t.Fatalf("NOOP after the overflow reported %d lines starting with %q, want the %d flag changes and its completion", len(lines)-1, lines[0], tc.messages)
				}
				for i, line := range lines[:tc.messages] {
					if !isSeenFlagChange(line, i+1) {
						t.Fatalf("NOOP after the overflow reported %q, want the flag change of message %d", line, i+1)
					}
				}
			})
		}
	}
}

// newRequestedFlagChangeDelayedTest has a watcher with SELECTED-DELAYED and
// FlagChange, and an expunge of message 1 by another session which that watch
// holds back until the watcher sends a command. What happens afterwards is
// queued behind it.
func newRequestedFlagChangeDelayedTest(t *testing.T) *limitGuard {
	t.Helper()
	g := newLimitGuard(t, 3, "NOTIFY SET (SELECTED-DELAYED (MessageNew MessageExpunge FlagChange)) (PERSONAL (MailboxName))")

	// Nothing is held back yet, so the flag which marks the message is
	// notified right away.
	g.change(`STORE 1 +FLAGS (\Deleted)`)
	line, err := g.watcher.readLine(10 * time.Second)
	// The in-memory backend writes flags in lower case.
	if err != nil || !strings.HasPrefix(line, "* 1 FETCH (") || !strings.Contains(strings.ToLower(line), `\deleted`) {
		t.Fatalf("got %q (%v), want the \\Deleted flag of message 1 to be notified", line, err)
	}
	g.change("EXPUNGE")
	return g
}

// requestedFlagChangeToggles requires lines to be the flag changes which
// limitGuard.flagChanges has made so far, in order: the first sets \Seen on
// message 1, the second removes it, and so on.
func requestedFlagChangeToggles(t *testing.T, lines []string) {
	t.Helper()
	for i, line := range lines {
		if !strings.HasPrefix(line, "* 1 FETCH (") || isSeenFlagChange(line, 1) != (i%2 == 0) {
			t.Fatalf("response %d is %q, want a flag change of message 1 with \\Seen set: %v", i+1, line, i%2 == 0)
		}
	}
}

// With SELECTED-DELAYED an expunge by another session waits for the client's
// next command, and the flag changes which follow are queued behind it. The
// client asked for them, so they stay there, and the next command reports the
// expunge and then every one of them.
func TestNotifyRequestedFlagChangesBehindDelayedExpunge(t *testing.T) {
	const flagChanges = 6

	g := newRequestedFlagChangeDelayedTest(t)
	g.flagChanges(flagChanges)
	g.sync()

	lines := strings.SplitAfter(g.watcher.cmd("NOOP"), "\r\n")
	// The expunge, the flag changes, the completion, and the empty rest.
	if len(lines) != flagChanges+3 || lines[0] != "* 1 EXPUNGE\r\n" {
		t.Fatalf("NOOP reported %d lines starting with %q, want the expunge, the %d flag changes and its completion", len(lines)-1, lines[0], flagChanges)
	}
	requestedFlagChangeToggles(t, lines[1:1+flagChanges])
}

// The flag changes queued behind a delayed expunge are updates the client is
// going to be sent, so the limit applies to them, and exactly: with the expunge,
// 1023 of them are held and 1024 are not. The overflow that follows loses none.
func TestNotifyDelayedExpungeLimitCountsRequestedFlagChanges(t *testing.T) {
	g := newRequestedFlagChangeDelayedTest(t)

	// With the expunge, 1023 flag changes make 1024 queued updates.
	g.flagChanges(1023)
	g.sync()

	g.flagChanges(1)
	g.overflow()

	lines := strings.SplitAfter(g.watcher.cmd("NOOP"), "\r\n")
	// The expunge, the flag changes, the completion, and the empty rest.
	if len(lines) != 1024+3 || lines[0] != "* 1 EXPUNGE\r\n" {
		t.Fatalf("NOOP after the overflow reported %d lines starting with %q, want the expunge, the 1024 flag changes and its completion", len(lines)-1, lines[0])
	}
	requestedFlagChangeToggles(t, lines[1:1+1024])
}
