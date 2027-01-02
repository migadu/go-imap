package imapserver_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/migadu/go-imap"
)

// The in-memory backend declares a notification overflow once more than 1024
// updates are queued for the selected mailbox. These tests pin where that limit
// applies and where it doesn't.

// limitGuard has a watcher with INBOX selected and a NOTIFY command sent, and a
// second connection with INBOX selected which makes the changes.
type limitGuard struct {
	t              *testing.T
	watcher, other *notifyTestConn
	// canSync says that the watch reports mailbox names, which sync needs.
	canSync bool
	// events counts the changes made since sync last returned.
	events int
	syncs  int
	// flagged counts the flag changes made so far.
	flagged int
}

// newLimitGuard starts a server with numMessages messages in INBOX and has the
// watcher send the NOTIFY command.
func newLimitGuard(t *testing.T, numMessages int, notify string) *limitGuard {
	t.Helper()
	addr, _, closer := newNotifyTestServer(t)
	t.Cleanup(closer)
	watcher, other := newImplicitNoopTest(t, addr, numMessages)
	implicitNoopNotify(t, watcher, notify)
	return &limitGuard{t: t, watcher: watcher, other: other, canSync: strings.Contains(notify, "MailboxName")}
}

// sync has the other connection create a mailbox and requires the LIST
// response for it to be the next thing the watcher is sent. The server handles
// the events raised for a watcher in order, so once this returns it has dealt
// with every earlier one, and it has sent the watcher nothing for them.
func (g *limitGuard) sync() {
	g.t.Helper()
	g.syncs++
	name := fmt.Sprintf("Sync%d", g.syncs)
	if resp := g.other.cmd("CREATE %s", name); !strings.Contains(resp, " OK ") {
		g.t.Fatalf("CREATE %s failed: %q", name, resp)
	}
	line, err := g.watcher.readLine(10 * time.Second)
	switch {
	case err != nil:
		g.t.Fatalf("waiting for the LIST response for %s: %v", name, err)
	case strings.Contains(line, "NOTIFICATIONOVERFLOW"):
		g.t.Fatalf("the watch ended before %s was created: %q", name, line)
	case !strings.HasPrefix(line, "* LIST ") || !strings.Contains(line, name):
		g.t.Fatalf("got %q, want the LIST response for %s and nothing before it", line, name)
	}
	g.events = 0
}

// change has the other connection run a command which raises one event for
// the watcher. The in-memory backend keeps 256 events for a watcher and drops
// what comes on top, so the test waits for the server before that many can be
// outstanding. It then does not matter how far the server falls behind.
//
// Without mailbox names there is nothing to wait for. The tests of such a
// watch only wait for an overflow, which a dropped event does not prevent: the
// queue is checked again after each of the events before it.
func (g *limitGuard) change(format string, args ...interface{}) {
	g.t.Helper()
	if g.canSync && g.events >= 200 {
		g.sync()
	}
	if resp := g.other.cmd(format, args...); !strings.Contains(resp, " OK ") {
		g.t.Fatalf("%s failed: %q", fmt.Sprintf(format, args...), resp)
	}
	g.events++
}

// flagChanges has the other connection change a flag of message 1 n times.
// Each one queues an update: the flag is set and removed in turn.
func (g *limitGuard) flagChanges(n int) {
	g.t.Helper()
	for i := 0; i < n; i++ {
		op := "+FLAGS"
		if g.flagged%2 == 1 {
			op = "-FLAGS"
		}
		g.change(`STORE 1 %s (\Seen)`, op)
		g.flagged++
	}
}

// appends has the other connection add n messages.
func (g *limitGuard) appends(n int) {
	g.t.Helper()
	for i := 0; i < n; i++ {
		g.change("APPEND INBOX {5}\r\nhello")
	}
}

// overflow requires the overflow response to be the next thing the watcher is
// sent.
func (g *limitGuard) overflow() {
	g.t.Helper()
	line, err := g.watcher.readLine(10 * time.Second)
	if err != nil || !strings.Contains(line, "[NOTIFICATIONOVERFLOW]") {
		g.t.Fatalf("got %q (%v) at 1025 queued updates, want the overflow response", line, err)
	}
}

// noop requires a NOOP of the watcher to report nothing.
func (g *limitGuard) noop() {
	g.t.Helper()
	if resp := g.watcher.cmd("NOOP"); strings.Count(resp, "\r\n") != 1 {
		g.t.Fatalf("NOOP reported %q, want only its completion", limitGuardHead(resp))
	}
}

// limitGuardHead returns the start of a response, for messages.
func limitGuardHead(resp string) string {
	if len(resp) > 160 {
		return resp[:160]
	}
	return resp
}

// A client which asked for no message events of the selected mailbox is told
// nothing about it, neither as things happen nor by its next command. All of
// it stays queued, flag changes included, it counts towards the limit, and the
// overflow that ends the suppression delivers it. (An EXPUNGE or UID EXPUNGE
// command would deliver the queue before that, without the flag changes. The
// client here sends neither.) The limit is exact: 1024 queued updates are
// held, 1025 are not.
func TestNotifySuppressedSelectedMailboxKeepsItsQueue(t *testing.T) {
	for _, tc := range implicitNoopWatches {
		t.Run(tc.name, func(t *testing.T) {
			g := newLimitGuard(t, 1, tc.notify)

			// One new message and six flag changes: seven queued updates.
			g.appends(1)
			g.flagChanges(6)
			if g.canSync {
				g.sync()
			}
			g.noop()

			g.flagChanges(1024 - 7)
			if g.canSync {
				g.sync()
			} else if line, err := g.watcher.readLine(200 * time.Millisecond); err == nil {
				// NOTIFY NONE reports no mailbox names, so there is nothing to
				// wait for. An overflow declared one update too early is only
				// caught if it is written within this time.
				t.Fatalf("got %q at 1024 queued updates, want nothing", line)
			}
			g.flagChanges(1)
			g.overflow()

			resp := g.watcher.cmd("NOOP")
			if !strings.HasPrefix(resp, "* 2 EXISTS\r\n* 1 FETCH (") {
				t.Errorf("NOOP response starts with %q, want the new message and the first flag change", limitGuardHead(resp))
			}
			if n := strings.Count(resp, "* 1 FETCH ("); n != 1024 || strings.Count(resp, "\r\n") != 1026 {
				t.Errorf("NOOP reported %d flag changes in %d lines, want the 1024 held back and nothing else", n, strings.Count(resp, "\r\n"))
			}
		})
	}
}

// The flag changes held back by such a watch are returned by the NOTIFY command
// that replaces it, also if the new watch leaves flag changes out (RFC 5465
// section 3.1: the accumulated changes are returned). Only the ones made after
// that command are dropped.
func TestNotifyReturnsFlagChangesHeldBackByEarlierWatch(t *testing.T) {
	for _, tc := range implicitNoopWatches {
		t.Run(tc.name, func(t *testing.T) {
			g := newLimitGuard(t, 2, tc.notify)

			g.change(`STORE 1 +FLAGS (\Seen)`)
			g.change(`STORE 2 +FLAGS (\Flagged)`)
			g.change(`STORE 1 -FLAGS (\Seen)`)
			if g.canSync {
				g.sync()
			}

			resp := implicitNoopNotify(t, g.watcher, "NOTIFY SET (SELECTED (MessageNew MessageExpunge)) (PERSONAL (MailboxName))")
			g.canSync = true
			lines := strings.SplitAfter(resp, "\r\n")
			if len(lines) != 5 || !strings.HasPrefix(lines[0], "* 1 FETCH (") || !strings.HasPrefix(lines[1], "* 2 FETCH (") || !strings.HasPrefix(lines[2], "* 1 FETCH (") {
				t.Fatalf("NOTIFY SET returned %q, want the three flag changes held back and its completion", resp)
			}

			g.change(`STORE 2 -FLAGS (\Flagged)`)
			g.sync()
			g.noop()
		})
	}
}

// limitGuardWatches report new and expunged messages of the selected mailbox
// and leave flag changes out. The second group is there for limitGuard.sync.
var limitGuardWatches = []struct {
	name   string
	notify string
}{
	{name: "Selected", notify: "NOTIFY SET (SELECTED (MessageNew MessageExpunge)) (PERSONAL (MailboxName))"},
	{name: "SelectedDelayed", notify: "NOTIFY SET (SELECTED-DELAYED (MessageNew MessageExpunge)) (PERSONAL (MailboxName))"},
}

// One STORE by another session changes more messages than the limit allows
// updates, and nothing else is going on. The watch leaves flag changes out, so
// it stays, and the next new message is notified.
func TestNotifyUnrequestedBulkStoreAlone(t *testing.T) {
	const messages = 1100

	for _, tc := range limitGuardWatches {
		t.Run(tc.name, func(t *testing.T) {
			addr, user, closer := newNotifyTestServer(t)
			defer closer()

			watcher := dialNotifyTest(t, addr)
			defer watcher.close()
			watcher.login(t)
			if resp := watcher.cmd("CREATE INBOX"); !strings.Contains(resp, " OK ") {
				t.Fatalf("CREATE failed: %q", resp)
			}
			for i := 0; i < messages; i++ {
				if _, err := user.Append(context.Background(), "INBOX", strings.NewReader("hello"), &imap.AppendOptions{}); err != nil {
					t.Fatalf("Append: %v", err)
				}
			}
			if resp := watcher.cmd("SELECT INBOX"); !strings.Contains(resp, " OK ") {
				t.Fatalf("SELECT failed: %q", resp)
			}
			implicitNoopNotify(t, watcher, tc.notify)

			other := dialNotifyTest(t, addr)
			defer other.close()
			other.login(t)
			if resp := other.cmd("SELECT INBOX"); !strings.Contains(resp, " OK ") {
				t.Fatalf("SELECT failed: %q", resp)
			}
			g := &limitGuard{t: t, watcher: watcher, other: other, canSync: true}

			g.change(`STORE 1:%d +FLAGS.SILENT (\Seen)`, messages)
			g.sync()

			g.appends(1)
			if line, err := watcher.readLine(10 * time.Second); err != nil || line != "* 1101 EXISTS\r\n" {
				t.Fatalf("got %q (%v), want the new message to be notified", line, err)
			}
			g.noop()
		})
	}
}

// With SELECTED-DELAYED an expunge by another session waits for the client's
// next command, and the new messages which follow are queued behind it. These
// the client is going to be sent, so the limit applies to them, and exactly.
func TestNotifyDelayedExpungeLimitCountsNewMessages(t *testing.T) {
	g := newLimitGuard(t, 3, "NOTIFY SET (SELECTED-DELAYED (MessageNew MessageExpunge)) (PERSONAL (MailboxName))")

	g.change(`STORE 1 +FLAGS (\Deleted)`)
	g.change("EXPUNGE")
	// With the expunge, 1023 new messages make 1024 queued updates.
	g.appends(1023)
	g.sync()

	g.appends(1)
	g.overflow()

	resp := g.watcher.cmd("NOOP")
	if !strings.HasPrefix(resp, "* 1 EXPUNGE\r\n* 3 EXISTS\r\n") {
		t.Errorf("NOOP response starts with %q, want the expunge and the first new message", limitGuardHead(resp))
	}
	if n := strings.Count(resp, " EXISTS\r\n"); n != 1024 || strings.Count(resp, "\r\n") != 1026 {
		t.Errorf("NOOP reported %d new messages in %d lines, want the expunge, 1024 new messages and its completion", n, strings.Count(resp, "\r\n"))
	}
}

// A client in IDLE under such a watch gets the expunges and the new messages it
// asked for as they happen, and nothing for any number of flag changes in
// between: no FETCH response, and no overflow.
func TestNotifyIdleUnrequestedFlagChanges(t *testing.T) {
	// More than the limit, before and after the expunge.
	const flagChanges = 1500

	for _, tc := range limitGuardWatches {
		t.Run(tc.name, func(t *testing.T) {
			g := newLimitGuard(t, 3, tc.notify)

			g.watcher.write("T90 IDLE\r\n")
			if line, err := g.watcher.readLine(10 * time.Second); err != nil || !strings.HasPrefix(line, "+") {
				t.Fatalf("got %q (%v), want the continuation request for IDLE", line, err)
			}

			g.flagChanges(flagChanges)
			g.sync()

			g.change(`STORE 2 +FLAGS (\Deleted)`)
			g.change("EXPUNGE")
			if line, err := g.watcher.readLine(10 * time.Second); err != nil || line != "* 2 EXPUNGE\r\n" {
				t.Fatalf("got %q (%v), want the expunge to be notified", line, err)
			}

			g.flagChanges(flagChanges)
			g.sync()

			g.appends(1)
			if line, err := g.watcher.readLine(10 * time.Second); err != nil || line != "* 3 EXISTS\r\n" {
				t.Fatalf("got %q (%v), want the new message to be notified", line, err)
			}

			g.watcher.write("DONE\r\n")
			if line, err := g.watcher.readLine(10 * time.Second); err != nil || !strings.HasPrefix(line, "T90 OK ") {
				t.Fatalf("got %q (%v), want the completion of IDLE", line, err)
			}
			g.noop()
		})
	}
}
