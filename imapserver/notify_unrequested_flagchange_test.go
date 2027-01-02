package imapserver_test

import (
	"strings"
	"testing"
	"time"
)

// A watch that reports new and expunged messages for the selected mailbox, but
// not flag changes, leaves nothing behind when a flag changes: the update is
// dropped for this client (RFC 5465 section 3.1). However many flags change, the
// watch must stay in place and none of the changes may be reported, neither as
// they happen nor later. The in-memory backend declares a notification overflow
// past 1024 queued updates, so the other connection changes well over that many.
func TestNotifyUnrequestedFlagChangesDoNotOverflow(t *testing.T) {
	const flagChanges = 1500

	for _, tc := range []struct {
		name   string
		notify string
		// fetch is what the FETCH response for the new message contains, when
		// the watch has MessageNew fetch attributes.
		fetch string
	}{
		{name: "Selected", notify: "NOTIFY SET (SELECTED (MessageNew MessageExpunge))"},
		{name: "SelectedDelayed", notify: "NOTIFY SET (SELECTED-DELAYED (MessageNew MessageExpunge))"},
		{name: "SelectedFetchAtts", notify: "NOTIFY SET (SELECTED (MessageNew (UID) MessageExpunge))", fetch: "* 2 FETCH (UID 2)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, _, closer := newNotifyTestServer(t)
			defer closer()

			watcher := dialNotifyTest(t, addr)
			defer watcher.close()
			watcher.login(t)
			if resp := watcher.cmd("CREATE INBOX"); !strings.Contains(resp, "OK") {
				t.Fatalf("CREATE failed: %q", resp)
			}
			watcher.appendMessage(t, "INBOX")
			if resp := watcher.cmd("SELECT INBOX"); !strings.Contains(resp, "OK") {
				t.Fatalf("SELECT failed: %q", resp)
			}
			if resp := watcher.cmd("%s", tc.notify); !strings.Contains(resp, "OK") {
				t.Fatalf("%s failed: %q", tc.notify, resp)
			}

			other := dialNotifyTest(t, addr)
			defer other.close()
			other.login(t)
			if resp := other.cmd("SELECT INBOX"); !strings.Contains(resp, "OK") {
				t.Fatalf("SELECT failed: %q", resp)
			}
			for i := 0; i < flagChanges; i++ {
				op := "+FLAGS"
				if i%2 == 1 {
					op = "-FLAGS"
				}
				if resp := other.cmd(`STORE 1 %s (\Seen)`, op); !strings.Contains(resp, "OK") {
					t.Fatalf("STORE %d failed: %q", i, resp)
				}
			}

			// The watcher sent no command meanwhile, so whatever the flag changes
			// produced is ahead of the notification for this message.
			other.appendMessage(t, "INBOX")
			sawExists := false
			for i := 0; i < 10 && !sawExists; i++ {
				line, err := watcher.readLine(5 * time.Second)
				if err != nil {
					t.Fatalf("waiting for the new message to be notified: %v", err)
				}
				switch {
				case strings.Contains(line, "NOTIFICATIONOVERFLOW"):
					t.Fatalf("flag changes the client did not ask for ended the watch: %q", line)
				case strings.Contains(line, "FLAGS"):
					t.Fatalf("a flag change the client did not ask for was reported: %q", line)
				case strings.HasPrefix(line, "* 2 EXISTS"):
					sawExists = true
				default:
					t.Fatalf("unexpected response before the new message: %q", line)
				}
			}
			if !sawExists {
				t.Fatal("the new message was not notified")
			}
			if tc.fetch != "" {
				line, err := watcher.readLine(5 * time.Second)
				if err != nil || !strings.HasPrefix(line, tc.fetch) {
					t.Fatalf("got %q (%v), want the new message's %q", line, err, tc.fetch)
				}
			}

			// The changes were dropped, not kept for the next command.
			resp := watcher.cmd("NOOP")
			if strings.Contains(resp, "NOTIFICATIONOVERFLOW") || strings.Contains(resp, "FETCH") {
				t.Errorf("NOOP reported %q, want only its completion", resp)
			}
		})
	}
}
