package imapserver_test

import (
	"strings"
	"testing"

	"github.com/migadu/go-imap"
)

// RFC 7162 §3.2.4 and RFC 9051 §6.4.5. A FETCH that sets \Seen
// still has to report the new modification sequence to a QRESYNC client
// that has disabled unsolicited notifications.
func TestFetchSeenUpdateWithNotifyNone(t *testing.T) {
	for _, item := range []string{"BODY[TEXT]<0.2>", "BINARY[1]<0.2>"} {
		for _, notify := range []string{"default", "none", "withoutFlagChange"} {
			t.Run(notify+"/"+item, func(t *testing.T) {
				caps := imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapBinary: {}, imap.CapCondStore: {}, imap.CapQResync: {}, imap.CapNotify: {}}
				rc := newSearchRev2Conn(t, caps)
				if !strings.Contains(rc.do("ENABLE QRESYNC"), "ENABLED QRESYNC") {
					t.Fatal("QRESYNC not enabled")
				}
				rc.appendOne("body")
				rc.do("SELECT INBOX")
				switch notify {
				case "none":
					rc.do("NOTIFY NONE")
				case "withoutFlagChange":
					rc.do("NOTIFY SET (SELECTED-DELAYED (MessageNew MessageExpunge))")
				}
				r := rc.do("FETCH 1 " + item)
				check := rc.do("FETCH 1 (FLAGS MODSEQ)")
				if !containsFlag(check, imap.FlagSeen) {
					t.Fatalf("message stayed unseen: %q", check)
				}
				_, mod, ok := strings.Cut(check, "MODSEQ (")
				if !ok {
					t.Fatalf("missing MODSEQ in control response %q", check)
				}
				mod, _, _ = strings.Cut(mod, ")")
				if !strings.Contains(r, "MODSEQ ("+mod+")") || !containsFlag(r, imap.FlagSeen) {
					t.Errorf("FETCH that set Seen omitted flag or new MODSEQ: %q; control: %q", r, check)
				}
			})
		}
	}
}
