package imapserver_test

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// delayedExpungeWatch reports new and expunged messages of the selected
// mailbox, the latter only once the client sends a command, and no flag
// changes. The second group is there for delayedExpungeTest.sync.
const delayedExpungeWatch = "NOTIFY SET (SELECTED-DELAYED (MessageNew MessageExpunge)) (PERSONAL (MailboxName))"

// delayedExpungeTest has a watcher with INBOX selected, three messages in it
// and delayedExpungeWatch installed, and a second connection with INBOX
// selected which makes the changes.
type delayedExpungeTest struct {
	t              *testing.T
	watcher, other *notifyTestConn
	// events counts the changes made since sync last returned.
	events int
	syncs  int
}

func newDelayedExpungeTest(t *testing.T) *delayedExpungeTest {
	t.Helper()
	addr, _, closer := newNotifyTestServer(t)
	t.Cleanup(closer)

	watcher := dialNotifyTest(t, addr)
	t.Cleanup(watcher.close)
	watcher.login(t)
	if resp := watcher.cmd("CREATE INBOX"); !strings.Contains(resp, " OK ") {
		t.Fatalf("CREATE failed: %q", resp)
	}
	for i := 0; i < 3; i++ {
		watcher.appendMessage(t, "INBOX")
	}
	if resp := watcher.cmd("SELECT INBOX"); !strings.Contains(resp, " OK ") {
		t.Fatalf("SELECT failed: %q", resp)
	}
	if resp := watcher.cmd("%s", delayedExpungeWatch); !strings.Contains(resp, " OK ") {
		t.Fatalf("%s failed: %q", delayedExpungeWatch, resp)
	}

	other := dialNotifyTest(t, addr)
	t.Cleanup(other.close)
	other.login(t)
	if resp := other.cmd("SELECT INBOX"); !strings.Contains(resp, " OK ") {
		t.Fatalf("SELECT failed: %q", resp)
	}
	return &delayedExpungeTest{t: t, watcher: watcher, other: other}
}

// sync has the other connection create a mailbox and requires the LIST
// response for it to be the next thing the watcher is sent. The server handles
// the events raised for a watcher in order, so once this returns it has dealt
// with every earlier one, and it has sent the watcher nothing for them.
func (dt *delayedExpungeTest) sync() {
	dt.t.Helper()
	dt.syncs++
	name := fmt.Sprintf("Sync%d", dt.syncs)
	if resp := dt.other.cmd("CREATE %s", name); !strings.Contains(resp, " OK ") {
		dt.t.Fatalf("CREATE %s failed: %q", name, resp)
	}
	line, err := dt.watcher.readLine(10 * time.Second)
	switch {
	case err != nil:
		dt.t.Fatalf("waiting for the LIST response for %s: %v", name, err)
	case strings.Contains(line, "NOTIFICATIONOVERFLOW"):
		dt.t.Fatalf("the watch ended before %s was created: %q", name, line)
	case !strings.HasPrefix(line, "* LIST ") || !strings.Contains(line, name):
		dt.t.Fatalf("got %q, want the LIST response for %s and nothing before it", line, name)
	}
	dt.events = 0
}

// change has the other connection run a command which raises one event for
// the watcher. The in-memory backend keeps 256 events for a watcher and drops
// what comes on top, so the test waits for the server before that many can be
// outstanding. It then does not matter how far the server falls behind.
func (dt *delayedExpungeTest) change(format string, args ...interface{}) {
	dt.t.Helper()
	if dt.events >= 200 {
		dt.sync()
	}
	if resp := dt.other.cmd(format, args...); !strings.Contains(resp, " OK ") {
		dt.t.Fatalf("%s failed: %q", fmt.Sprintf(format, args...), resp)
	}
	dt.events++
}

// expunge has the other connection expunge message 1.
func (dt *delayedExpungeTest) expunge() {
	dt.t.Helper()
	dt.change(`STORE 1 +FLAGS (\Deleted)`)
	dt.change("EXPUNGE")
}

// flagChanges has the other connection change a flag of message 1 n times.
func (dt *delayedExpungeTest) flagChanges(n int) {
	dt.t.Helper()
	for i := 0; i < n; i++ {
		op := "+FLAGS"
		if i%2 == 1 {
			op = "-FLAGS"
		}
		dt.change(`STORE 1 %s (\Seen)`, op)
	}
}

// appends has the other connection add n messages.
func (dt *delayedExpungeTest) appends(n int) {
	dt.t.Helper()
	for i := 0; i < n; i++ {
		dt.change("APPEND INBOX {5}\r\nhello")
	}
}

// With SELECTED-DELAYED an expunge by another session waits for the client's
// next command, and everything which happens afterwards is queued behind it.
// Flag changes the watch leaves out are never sent to the client, so they must
// not pile up there: however many follow the expunge, the watch stays, and the
// next command reports the expunge and no flags.
func TestNotifyUnrequestedFlagChangesBehindDelayedExpunge(t *testing.T) {
	dt := newDelayedExpungeTest(t)

	dt.expunge()
	// More than the 1024 queued updates after which the in-memory backend
	// declares a notification overflow.
	dt.flagChanges(1100)
	dt.sync()

	resp := dt.watcher.cmd("NOOP")
	if !strings.HasPrefix(resp, "* 1 EXPUNGE\r\n") || strings.Count(resp, "\r\n") != 2 {
		t.Errorf("NOOP reported %d lines starting with %q, want the expunge and its completion", strings.Count(resp, "\r\n"), delayedExpungeHead(resp))
	}
}

// The limit on queued updates still holds behind a delayed expunge, and it
// counts exactly what the client is going to be sent: the expunge and the new
// messages, not the flag changes in between.
func TestNotifyDelayedExpungeLimitIgnoresFlagChanges(t *testing.T) {
	dt := newDelayedExpungeTest(t)

	dt.expunge()
	dt.flagChanges(1100)
	// With the expunge, 1023 new messages make 1024 queued updates, which is
	// the most the backend holds.
	dt.appends(1023)
	dt.sync()

	// One more is over the limit.
	dt.appends(1)
	line, err := dt.watcher.readLine(10 * time.Second)
	if err != nil || !strings.Contains(line, "NOTIFICATIONOVERFLOW") {
		t.Fatalf("got %q (%v) at 1025 queued updates, want the overflow response", line, err)
	}

	// Notifications are off now and the queue is delivered: the expunge and
	// the 1024 new messages. The flag changes are not in it.
	resp := dt.watcher.cmd("NOOP")
	if !strings.HasPrefix(resp, "* 1 EXPUNGE\r\n* 3 EXISTS\r\n") {
		t.Errorf("NOOP response starts with %q, want the expunge and the first new message", delayedExpungeHead(resp))
	}
	if n := strings.Count(resp, " EXISTS\r\n"); n != 1024 || !strings.Contains(resp, "* 1026 EXISTS\r\n") {
		t.Errorf("NOOP reported %d new messages, want 1024 up to number 1026", n)
	}
	if n := strings.Count(resp, "FETCH"); n != 0 {
		t.Errorf("NOOP reported %d flag changes the client did not ask for", n)
	}
}

// delayedExpungeHead returns the start of a response, for messages.
func delayedExpungeHead(resp string) string {
	if len(resp) > 120 {
		return resp[:120]
	}
	return resp
}
