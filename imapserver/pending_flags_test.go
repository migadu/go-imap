package imapserver_test

import (
	"strings"
	"testing"
	"time"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
	"github.com/migadu/go-imap/imapserver/imapmemserver"
)

func (c *storeTestConn) mustOK(tag, cmd string) string {
	c.t.Helper()
	r := c.do(tag, cmd)
	if !strings.Contains(r, tag+" OK") {
		c.t.Fatalf("%s: %q", cmd, r)
	}
	return r
}

// Check every snapshot. Even if a later FETCH corrects it, a stale unsolicited
// update can roll back a client's view of the flags or modification sequence.
func checkSeenAndFlagged(t *testing.T, resp string) {
	t.Helper()
	found := false
	for line := range strings.SplitSeq(resp, "\r\n") {
		if !strings.Contains(line, "FLAGS (") {
			continue
		}
		found = true
		if !containsFlag(line, imap.FlagFlagged) || !containsFlag(line, imap.FlagSeen) {
			t.Errorf("want both flags in %q, full response: %q", line, resp)
		}
	}
	if !found {
		t.Errorf("no flags reported: %q", resp)
	}
}

func TestStoreQueuedFlagChanges(t *testing.T) {
	for _, cmd := range []string{
		`UID STORE 1 +FLAGS (\Seen)`,
		`STORE 1 +FLAGS.SILENT (\Seen)`,
		`UID STORE 1 (UNCHANGEDSINCE 3) +FLAGS.SILENT (\Seen)`,
	} {
		t.Run(cmd, func(t *testing.T) {
			c := newStoreTestConn(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapCondStore: {}}, 1)
			peer := c.dialPeer()
			peer.mustOK("peer", `STORE 1 +FLAGS (\Flagged)`)

			// .SILENT suppresses our change, but the client still needs to
			// learn about the peer's change (RFC 9051 section 6.4.6).
			r := c.mustOK("store", cmd)
			checkSeenAndFlagged(t, r)
			if strings.Contains(cmd, "UNCHANGEDSINCE") {
				// APPEND, peer, STORE have MODSEQ 2, 3, 4 respectively.
				if !strings.Contains(r, "MODSEQ (4)") || strings.Contains(r, "MODSEQ (3)") {
					t.Errorf("want only the new MODSEQ: %q", r)
				}
			}
			checkSeenAndFlagged(t, peer.mustOK("poll", "NOOP"))

			// A second silent change has no pending peer update to deliver.
			if r := c.mustOK("clear", `STORE 1 -FLAGS.SILENT (\Seen)`); strings.Contains(r, "FETCH") {
				t.Errorf("unexpected echo of silent STORE: %q", r)
			}
		})
	}
}

func TestFetchQueuedFlagChanges(t *testing.T) {
	for _, cmd := range []string{
		"UID FETCH 1 (BODY[TEXT] MODSEQ)",
		"FETCH 1 (FLAGS MODSEQ)",
		"UID FETCH 1 (BODY.PEEK[TEXT] MODSEQ)",
	} {
		t.Run(cmd, func(t *testing.T) {
			c := newStoreTestConn(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapCondStore: {}}, 1)
			peer := c.dialPeer()
			peer.mustOK("flag", `STORE 1 +FLAGS (\Flagged)`)
			// A non-PEEK body fetch sets \Seen itself.
			if !strings.Contains(cmd, "BODY[TEXT]") {
				peer.mustOK("seen", `STORE 1 +FLAGS (\Seen)`)
			}
			r := c.mustOK("get", cmd)
			checkSeenAndFlagged(t, r)
			if !strings.Contains(r, "MODSEQ (4)") || strings.Contains(r, "MODSEQ (3)") {
				t.Errorf("want only the new MODSEQ: %q", r)
			}
		})
	}
}

// A sequence command cannot flush the EXPUNGE. A newer snapshot behind
// that barrier must still supersede an older one in front of it.
func TestQueuedFlagsAcrossExpunge(t *testing.T) {
	c := newStoreTestConn(t, imap.CapSet{imap.CapIMAP4rev1: {}}, 2)
	peer := c.dialPeer()
	peer.mustOK("flag", `STORE 2 +FLAGS (\Flagged)`)
	peer.mustOK("del", `STORE 1 +FLAGS (\Deleted)`)
	peer.mustOK("exp", "EXPUNGE")
	peer.mustOK("seen", `UID STORE 2 +FLAGS (\Seen)`)

	r := c.mustOK("fetch", "FETCH 2 (UID FLAGS)")
	if !strings.Contains(r, "* 2 FETCH (UID 2 FLAGS (") || !containsFlag(r, imap.FlagDeleted) || strings.Contains(r, "EXPUNGE") {
		t.Fatalf("wrong pre-expunge view: %q", r)
	}
	poll := c.mustOK("poll", "NOOP")
	if !strings.Contains(poll, "* 1 EXPUNGE") || !strings.Contains(poll, "* 1 FETCH (UID 2 FLAGS (") {
		t.Fatalf("want renumbered update for UID 2: %q", poll)
	}
	for line := range strings.SplitSeq(r+poll, "\r\n") {
		if strings.Contains(line, "UID 2 ") {
			checkSeenAndFlagged(t, line)
		}
	}
}

// The FETCH before STORE only drains the queue up to the EXPUNGE.
// The pending update for UID 2 now refers to sequence number 1.
func TestStoreQueuedFlagsAfterPartialPoll(t *testing.T) {
	c := newStoreTestConn(t, imap.CapSet{imap.CapIMAP4rev1: {}}, 2)
	peer := c.dialPeer()
	peer.mustOK("del", `STORE 1 +FLAGS (\Deleted)`)
	peer.mustOK("exp", "EXPUNGE")
	peer.mustOK("flag", `UID STORE 2 +FLAGS (\Flagged \Seen)`)
	if r := c.mustOK("get", "FETCH 2 UID"); !containsFlag(r, imap.FlagDeleted) || strings.Contains(r, "EXPUNGE") {
		t.Fatal(r)
	}
	r := c.mustOK("store", `UID STORE 2 -FLAGS.SILENT (\Seen)`)
	if !strings.Contains(r, "* 1 EXPUNGE\r\n* 1 FETCH (UID 2 FLAGS (") || !containsFlag(r, imap.FlagFlagged) || containsFlag(r, imap.FlagSeen) {
		t.Errorf("want the remaining flag on renumbered UID 2: %q", r)
	}
}

func (c *notifyTestConn) mustOK(cmd string) string {
	c.t.Helper()
	r := c.cmd("%s", cmd)
	if !strings.Contains(r, " OK ") {
		c.t.Fatalf("%s: %q", cmd, r)
	}
	return r
}

// Suppression can keep a peer's update queued across multiple commands.
func TestStoreQueuedFlagsAfterNotifyNone(t *testing.T) {
	addr, _, stop := newNotifyTestServer(t)
	defer stop()
	c := dialNotifyTest(t, addr)
	defer c.close()
	c.login(t)
	peer := dialNotifyTest(t, addr)
	defer peer.close()
	peer.login(t)

	c.mustOK("CREATE INBOX")
	c.appendMessage(t, "INBOX")
	c.mustOK("SELECT INBOX")
	c.mustOK("NOTIFY NONE")
	peer.mustOK("SELECT INBOX")
	peer.mustOK(`STORE 1 +FLAGS (\Flagged)`)
	if r := c.mustOK(`UID STORE 1 +FLAGS.SILENT (\Seen)`); strings.Contains(r, "FETCH") {
		t.Fatalf("flags delivered during NOTIFY NONE: %q", r)
	}
	r := c.mustOK("NOTIFY SET (SELECTED (MessageNew MessageExpunge FlagChange))")
	checkSeenAndFlagged(t, r+c.mustOK("NOOP"))
}

// Hold the first flag notification in the encoder until the client issues
// its command. Slow writes give the command a chance to interrupt the batch.
type slowFlagNotifications struct{ started chan struct{} }

func (s *slowFlagNotifications) Write(b []byte) (int, error) {
	line := string(b)
	switch {
	case strings.Contains(line, " STORE 3 "), strings.Contains(line, " FETCH 3 "):
		close(s.started)
	case strings.HasPrefix(line, "* 1 FETCH "):
		select {
		case <-s.started:
		case <-time.After(5 * time.Second):
		}
		time.Sleep(10 * time.Millisecond)
	case strings.HasPrefix(line, "* 2 FETCH "):
		time.Sleep(10 * time.Millisecond)
	}
	return len(b), nil
}

func TestFlagsDuringNotifyBatch(t *testing.T) {
	for _, cmd := range []string{`STORE 3 +FLAGS (\Seen)`, "FETCH 3 BODY[TEXT]"} {
		t.Run(cmd, func(t *testing.T) {
			m := imapmemserver.New()
			m.AddUser(imapmemserver.NewUser("user", "pass"))
			s := imapserver.New(&imapserver.Options{
				NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
					return m.NewSession(), nil, nil
				},
				Caps:         imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapNotify: {}},
				InsecureAuth: true,
				DebugWriter:  &slowFlagNotifications{started: make(chan struct{})},
			})
			ln := mustListen(t)
			go s.Serve(ln)
			defer s.Close()
			c := dialNotifyTest(t, ln.Addr().String())
			defer c.close()
			c.login(t)
			c.mustOK("CREATE INBOX")
			for range 3 {
				c.appendMessage(t, "INBOX")
			}
			c.mustOK("SELECT INBOX")
			c.mustOK("NOTIFY SET (SELECTED (MessageNew MessageExpunge FlagChange))")
			peer := dialNotifyTest(t, ln.Addr().String())
			defer peer.close()
			peer.login(t)
			peer.mustOK("SELECT INBOX")
			peer.mustOK(`STORE 1:3 +FLAGS.SILENT (\Flagged)`)

			if r, err := c.readLine(5 * time.Second); err != nil || !strings.HasPrefix(r, "* 1 FETCH ") {
				t.Fatalf("first notification: %q, %v", r, err)
			}
			r := c.mustOK(cmd)
			seen := false
			for line := range strings.SplitSeq(r, "\r\n") {
				if !strings.HasPrefix(line, "* 3 FETCH ") {
					continue
				}
				if seen && !containsFlag(line, imap.FlagSeen) {
					t.Fatalf("message 3 reverted to the old flags: %q", r)
				}
				seen = containsFlag(line, imap.FlagSeen)
			}
			if !seen {
				t.Errorf("missing updated flags for message 3: %q", r)
			}
		})
	}
}
