package imapserver_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
)

// NOTIFY NONE keeps EXISTS from being sent, so the client can't know about the
// new message and has no sequence number for it. UID FETCH must not make one
// up, nor mark a message as read which it doesn't return.
func TestUIDFetchUnannouncedWithNotifyNone(t *testing.T) {
	addr, _, closeServer := newNotifyTestServer(t)
	defer closeServer()
	c := dialNotifyTest(t, addr)
	defer c.close()
	c.login(t)
	peer := dialNotifyTest(t, addr)
	defer peer.close()
	peer.login(t)

	const msg = "Subject: test\r\n\r\nhello"
	for _, cmd := range []string{
		"CREATE INBOX",
		fmt.Sprintf("APPEND INBOX {%d}\r\n%s", len(msg), msg),
		"SELECT INBOX",
		"NOTIFY NONE",
	} {
		if r := c.cmd("%s", cmd); !strings.Contains(r, " OK ") {
			t.Fatalf("%s: %q", cmd, r)
		}
	}
	for _, cmd := range []string{"SELECT INBOX", fmt.Sprintf("APPEND INBOX {%d}\r\n%s", len(msg), msg)} {
		if r := peer.cmd("%s", cmd); !strings.Contains(r, " OK ") {
			t.Fatalf("%s: %q", cmd, r)
		}
	}

	r := c.cmd("UID FETCH 1:2 BODY[TEXT]")
	if !strings.Contains(r, "* 1 FETCH (UID 1 ") || !strings.Contains(r, " OK ") {
		t.Errorf("known message missing: %q", r)
	}
	if strings.Contains(r, "* 0 FETCH") || strings.Contains(r, "UID 2 ") {
		t.Errorf("got a FETCH response for a message the client doesn't know: %q", r)
	}
	if r := peer.cmd("UID FETCH 2 FLAGS"); !strings.Contains(r, "UID 2 FLAGS ()") {
		t.Errorf("unreturned message was marked as read: %q", r)
	}
}

// The last flags reported for a message must be the current ones, even if a
// change made by another client is still queued when FETCH sets \Seen.
func TestFetchSeenFollowsQueuedFlagChange(t *testing.T) {
	c := newStoreTestConn(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapCondStore: {}}, 1)
	peer := c.dialPeer()
	if r := peer.do("s", `STORE 1 +FLAGS (\Flagged)`); !strings.Contains(r, "s OK") {
		t.Fatal(r)
	}
	r := c.do("fetch", "FETCH 1 BODY[TEXT]")
	i := strings.LastIndex(r, "FLAGS (")
	if i < 0 {
		t.Fatalf("no flags reported: %q", r)
	}
	last, _, _ := strings.Cut(r[i:], ")")
	if !containsFlag(last+")", imap.FlagSeen) || !containsFlag(last+")", imap.FlagFlagged) {
		t.Errorf("last reported %q, want both \\Seen and \\Flagged: %q", last, r)
	}
}
