package imapserver_test

import (
	"strings"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
)

// RFC 7888 §5 requires TOOBIG on a tagged BAD for an APPEND over the
// LITERAL- bound. Related to Hebin Lv's emersion/go-imap#824 (e33e20d).
// Send the whole literal so the server can drain it and reuse the connection.
func TestAppendLiteralMinusResponseCode(t *testing.T) {
	caps := imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapCatenate: {}, imap.CapBinary: {}, imap.CapUTF8Accept: {}}
	rc := dialSearchRev2Conn(t, caps, func(s imapserver.Session) imapserver.Session {
		return &catenateSession{Session: s, limit: 1 << 20}
	})
	large := "{4097+}\r\n" + strings.Repeat("a", 4097)
	for _, state := range []string{"before login", "after login"} {
		if state == "after login" {
			rc.do("LOGIN " + searchRev2Username + " " + searchRev2Password)
			rc.do("ENABLE UTF8=ACCEPT")
		}
		if caps := rc.do("CAPABILITY"); !strings.Contains(caps, " LITERAL-") {
			t.Fatalf("%s: expected LITERAL-, got %q", state, caps)
		}
		for _, tc := range []struct{ name, data string }{
			{"plain", large},
			{"binary", "~" + large},
			{"UTF8", "UTF8 (~" + large + ")"},
			{"CATENATE", "CATENATE (TEXT {1+}\r\nx TEXT " + large + " TEXT {1+}\r\ny)"},
		} {
			_, tagged := rc.try("APPEND INBOX " + tc.data)
			if !strings.Contains(tagged, " BAD [TOOBIG] ") {
				t.Errorf("%s %s: got %q, want BAD [TOOBIG]", state, tc.name, tagged)
			}
			rc.requireInSync(tc.name)
		}
	}
	if resp := rc.do("STATUS INBOX (MESSAGES)"); !strings.Contains(resp, "MESSAGES 0") {
		t.Fatalf("rejected APPEND stored a message: %q", resp)
	}

	// The limit applies per non-synchronizing literal, not per message.
	boundary := "{4096+}\r\n" + strings.Repeat("a", 4096)
	rc.do("APPEND INBOX " + boundary)
	rc.do("APPEND INBOX CATENATE (TEXT " + boundary + " TEXT {1+}\r\nx)")
}

// A server configured with LITERAL+ advertises it only after login.
func TestAppendLiteralPlusAfterLogin(t *testing.T) {
	rc := dialSearchRev2Conn(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapLiteralPlus: {}}, nil)
	cmd := "APPEND INBOX {4097+}\r\n" + strings.Repeat("a", 4097)
	if _, tagged := rc.try(cmd); !strings.Contains(tagged, " BAD [TOOBIG] ") {
		t.Errorf("before login: got %q, want BAD [TOOBIG]", tagged)
	}
	rc.do("LOGIN " + searchRev2Username + " " + searchRev2Password)
	rc.do(cmd)
	if resp := rc.do("STATUS INBOX (MESSAGES)"); !strings.Contains(resp, "MESSAGES 1") {
		t.Fatalf("want only the post-login message, got %q", resp)
	}
}

// A missing BINARY capability also causes a BAD. The LITERAL- violation
// still requires TOOBIG, and a small literal8 still gets CLIENTBUG.
func TestAppendLiteralMinusWithoutBinary(t *testing.T) {
	rc := newSearchRev2Conn(t, imap.CapSet{imap.CapIMAP4rev1: {}})
	for _, tc := range []struct{ literal, code string }{
		{"~{1+}\r\nx", "CLIENTBUG"},
		{"~{4097+}\r\n" + strings.Repeat("x", 4097), "TOOBIG"},
	} {
		_, tagged := rc.try("APPEND INBOX " + tc.literal)
		if !strings.Contains(tagged, " BAD ["+tc.code+"] ") {
			t.Errorf("got %q, want BAD [%s]", tagged, tc.code)
		}
		rc.requireInSync("rejected literal8")
	}
}
