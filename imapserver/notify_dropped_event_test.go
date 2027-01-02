package imapserver_test

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// droppedEventFlagChanges is the number of flag changes made one by one while
// the server cannot take the watcher's events. It is more than the 256 events
// which the in-memory backend keeps for a watcher: the ones raised on top of
// that are dropped.
const droppedEventFlagChanges = 300

// An update can be queued for the selected mailbox while the event raised for
// it is dropped, because the watcher already has 256 events waiting. Such an
// update must not stay in the queue until the client sends a command.
//
// Here the server is held in the write of a notification for the watcher while
// another session changes a flag more than 256 times, each change raising an
// event, then adds a message, then changes the flag some more. The events kept
// for the watcher are all flag events, and the one for the new message is not
// among them. The watch leaves flag changes out, so nothing is written for
// them. The backend still delivers the queue on each flag event it handles, and
// that is what tells the client about the new message.
func TestNotifyNewMessageWithDroppedEvent(t *testing.T) {
	for _, tc := range limitGuardWatches {
		t.Run(tc.name, func(t *testing.T) {
			stall := newNotifyWriteStall("* LIST ")
			addr := newBulkStoreTest(t, stall.hook)

			watcher := bulkStoreDial(t, addr, true)
			implicitNoopNotify(t, watcher, tc.notify)
			other := bulkStoreDial(t, addr, true)
			// The third connection has no mailbox selected, so the watcher is
			// the only one to be sent anything for its commands.
			third := bulkStoreDial(t, addr, false)

			flagged := 0
			flagChanges := func(n int) {
				t.Helper()
				for i := 0; i < n; i++ {
					op := "+FLAGS"
					if flagged%2 == 1 {
						op = "-FLAGS"
					}
					if resp := other.cmd(`STORE 1 %s.SILENT (\Seen)`, op); !strings.Contains(resp, " OK ") {
						t.Fatalf("STORE failed: %q", resp)
					}
					flagged++
				}
			}

			stall.arm()
			if resp := third.cmd("CREATE Other"); !strings.Contains(resp, " OK ") {
				t.Fatalf("CREATE failed: %q", resp)
			}
			stall.wait(t)
			flagChanges(droppedEventFlagChanges)
			// There is no room left for the event of the new message.
			other.appendMessage(t, "INBOX")
			flagChanges(20)
			stall.resume(t)

			line, err := watcher.readLine(10 * time.Second)
			if err != nil || !strings.HasPrefix(line, "* LIST ") || !strings.Contains(line, "Other") {
				t.Fatalf("got %q (%v), want the LIST response for Other", line, err)
			}
			want := fmt.Sprintf("* %d EXISTS\r\n", bulkStoreMessages+1)
			if line, err := watcher.readLine(10 * time.Second); err != nil || line != want {
				t.Fatalf("got %q (%v), want %q without a command of the watcher", line, err, want)
			}

			// The server has taken at least one of the watcher's events by now,
			// so there is room for another. It is handled after the ones which
			// were kept, and none of those has anything more written.
			if resp := third.cmd("CREATE Last"); !strings.Contains(resp, " OK ") {
				t.Fatalf("CREATE failed: %q", resp)
			}
			line, err = watcher.readLine(10 * time.Second)
			if err != nil || !strings.HasPrefix(line, "* LIST ") || !strings.Contains(line, "Last") {
				t.Fatalf("got %q (%v) after the new message, want the LIST response for Last", line, err)
			}
			if resp := watcher.cmd("NOOP"); strings.Count(resp, "\r\n") != 1 {
				t.Errorf("NOOP reported %q, want only its completion", limitGuardHead(resp))
			}
		})
	}
}
