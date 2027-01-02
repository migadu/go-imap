package imapserver_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
)

// Read the wire directly so the client's own wildcard matching cannot mask
// which messages the backend selected.
func TestUIDStarLastLiveMessage(t *testing.T) {
	rc := newSearchRev2Conn(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapUIDPlus: {}})
	for _, subject := range []string{"one", "two", "three", "four"} {
		rc.appendOne(subject)
	}
	rc.do("SELECT INBOX")
	rc.do(`UID STORE 2,4 +FLAGS.SILENT (\Deleted)`)
	rc.do("UID EXPUNGE 2,4")

	// UIDNEXT is 5 and the last sequence number is 2, but * means UID 3
	// in every UID set, including when a range begins above it (RFC 9051 §9).
	for _, set := range []string{"*", "99:*", "*:99"} {
		if got := rc.do("UID FETCH " + set + " (UID)"); !strings.Contains(got, "* 2 FETCH (UID 3)\r\n") || strings.Count(got, " FETCH (") != 1 {
			t.Errorf("UID FETCH %s = %q, want only UID 3", set, got)
		}
	}
	if got := rc.do("UID SEARCH UID *"); !strings.Contains(got, "* SEARCH 3\r\n") {
		t.Errorf("UID SEARCH UID * = %q, want UID 3", got)
	}
	rc.do(`UID STORE * +FLAGS.SILENT (\Flagged)`)
	if got := rc.do("UID SEARCH FLAGGED"); !strings.Contains(got, "* SEARCH 3\r\n") {
		t.Errorf("after UID STORE *, UID SEARCH FLAGGED = %q, want UID 3", got)
	}
}

func TestUIDStarMixedSet(t *testing.T) {
	rc := newSearchRev2Conn(t, imap.CapSet{imap.CapIMAP4rev1: {}})
	rc.appendOne("one")
	rc.appendOne("two")
	rc.do("SELECT INBOX")
	// Replacing * with 2 in place produces the unsorted set 1,99,2,
	// on which a binary search will miss 2.
	for _, set := range []string{"1,99,*", "1,99,101:*"} {
		if got := rc.do("UID SEARCH UID " + set); !strings.Contains(got, "* SEARCH 1 2\r\n") {
			t.Errorf("UID SEARCH UID %s = %q, want UIDs 1 and 2", set, got)
		}
	}
}

func TestUIDExpungeStar(t *testing.T) {
	rc := newSearchRev2Conn(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapUIDPlus: {}})
	rc.appendOne("one")
	rc.appendOne("two")
	rc.appendOne("three")
	rc.do("SELECT INBOX")
	rc.do(`STORE 1:3 +FLAGS.SILENT (\Deleted)`)
	// Each command must resolve * once, against the live mailbox at that
	// command, even though all messages are marked deleted.
	for _, tc := range []struct{ set, remaining string }{
		{"*", "1 2"},
		{"99:*", "1"},
	} {
		rc.do("UID EXPUNGE " + tc.set)
		if got := rc.do("UID SEARCH ALL"); !strings.Contains(got, "* SEARCH "+tc.remaining+"\r\n") {
			t.Errorf("after UID EXPUNGE %s, UID SEARCH ALL = %q, want %s", tc.set, got, tc.remaining)
		}
	}
}

// MULTISEARCH applies the same criteria to each mailbox. Resolving * in
// the first view must not replace the wildcard for the rest.
func TestMultiSearchStarPerMailbox(t *testing.T) {
	rc := newSearchRev2Conn(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapESearch: {}, imap.CapMultiSearch: {}})
	rc.appendOne("one")
	rc.appendOne("two")
	rc.do("SELECT INBOX")
	rc.do("CREATE Other")
	rc.do("COPY 1 Other")
	for _, criteria := range []string{"UID *", "*", "NOT NOT UID *", "OR UID * UID 99"} {
		got := rc.do("ESEARCH IN (MAILBOXES (INBOX Other)) " + criteria)
		if !strings.Contains(got, " UID ALL 2\r\n") || !strings.Contains(got, " UID ALL 1\r\n") {
			t.Errorf("%s = %q, want INBOX UID 2 and Other UID 1", criteria, got)
		}
	}
}

// The other dynamic UID set, $, denotes the saved search result. An empty
// result must match no messages, not the last one or every deleted message.
func TestUIDExpungeSavedSet(t *testing.T) {
	rc := newSearchRev2Conn(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapUIDPlus: {}, imap.CapESearch: {}, imap.CapSearchRes: {}})
	rc.appendOne("one")
	rc.appendOne("two")
	rc.do("SELECT INBOX")
	rc.do(`STORE 1:2 +FLAGS.SILENT (\Deleted)`)
	for _, tc := range []struct{ uid, remaining string }{
		{"99", "1 2"},
		{"1", "2"},
	} {
		rc.do("UID SEARCH RETURN (SAVE) UID " + tc.uid)
		rc.do("UID EXPUNGE $")
		if got := rc.do("UID SEARCH ALL"); !strings.Contains(got, "* SEARCH "+tc.remaining+"\r\n") {
			t.Errorf("after UID EXPUNGE $ for UID %s: %q, want %s", tc.uid, got, tc.remaining)
		}
	}
}

// A UID command can report a new highest UID only after the mailbox size
// update that lets the client identify it. Flag changes must stay behind
// the answer, or the client could take one for the requested data.
func TestUIDStarPendingUpdates(t *testing.T) {
	for _, command := range []string{"UID FETCH * BODY.PEEK[TEXT]", `UID STORE * +FLAGS (\Seen)`} {
		t.Run(command+"/expunge", func(t *testing.T) {
			c := newStoreTestConn(t, imap.CapSet{imap.CapIMAP4rev1: {}}, 2)
			peer := c.dialPeer()
			for i, cmd := range []string{`STORE 1 +FLAGS (\Flagged)`, `STORE 2 +FLAGS.SILENT (\Deleted)`, "EXPUNGE"} {
				if r := peer.do(fmt.Sprintf("p%d", i), cmd); !strings.Contains(r, " OK ") {
					t.Fatal(r)
				}
			}
			got := c.do("a", command)
			want := "* 2 EXPUNGE\r\n* 1 FETCH (UID 1 "
			if !strings.HasPrefix(got, want) || !strings.Contains(got, "a OK") {
				t.Fatalf("%s: %q, want EXPUNGE then UID 1", command, got)
			}
			first, _, _ := strings.Cut(strings.TrimPrefix(got, want), "\r\n")
			if strings.Contains(command, "FETCH") && !strings.Contains(first, "BODY[TEXT]") || strings.Contains(command, "STORE") && !containsFlag(first, imap.FlagSeen) {
				t.Errorf("queued flags overtook the command response: %q", got)
			}
		})
	}
	for _, set := range []string{"*", "2"} {
		t.Run("store-after-append/"+set, func(t *testing.T) {
			c := newStoreTestConn(t, imap.CapSet{imap.CapIMAP4rev1: {}}, 1)
			c.dialPeer().appendMessage("p")
			got := c.do("a", "UID STORE "+set+` +FLAGS (\Seen)`)
			if !strings.HasPrefix(got, "* 2 EXISTS\r\n* 2 FETCH (UID 2 FLAGS ") || !containsFlag(got, imap.FlagSeen) || !strings.Contains(got, "a OK") {
				t.Errorf("want EXISTS before the UID STORE result, got %q", got)
			}
		})
	}
}
