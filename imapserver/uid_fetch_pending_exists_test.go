package imapserver_test

import (
	"strings"
	"testing"

	"github.com/migadu/go-imap"
)

// A peer can append while this session still has the EXISTS queued. A UID
// FETCH for the new message must announce EXISTS before referring to its
// sequence number (RFC 9051 §§7.4.1, 7.5.2, 9).
func TestUIDFetchPendingExists(t *testing.T) {
	for _, tc := range []struct {
		name    string
		item    string
		examine bool
		seen    bool
	}{
		{"select-body", "BODY[TEXT]<0.2>", false, true},
		{"examine-body", "BODY[TEXT]<0.2>", true, false},
		{"select-binary", "BINARY[1]<0.2>", false, true},
		{"examine-binary", "BINARY[1]<0.2>", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapBinary: {}}
			c := newStoreTestConn(t, caps, 1)
			if tc.examine {
				if r := c.do("ex", "EXAMINE INBOX"); !strings.Contains(r, "ex OK [READ-ONLY]") {
					t.Fatal(r)
				}
			}
			peer := c.dialPeer()
			peer.appendMessage("append")
			r := c.do("fetch", "UID FETCH 2 ("+tc.item+" FLAGS)")
			exists := strings.Index(r, "* 2 EXISTS")
			fetch := strings.Index(r, "* 2 FETCH")
			if strings.Contains(r, "* 0 FETCH") || exists < 0 || fetch < exists || !strings.Contains(r, "fetch OK") {
				t.Errorf("UID FETCH should deliver the new message after EXISTS: %q", r)
			}
			if next := c.do("check", "UID FETCH 2 FLAGS"); containsFlag(next, imap.FlagSeen) != tc.seen {
				t.Errorf("expected seen=%v: %q", tc.seen, next)
			}
		})
	}
}
