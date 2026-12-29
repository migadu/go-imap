package imapserver_test

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
)

type countingAppendLimitSession struct {
	imapserver.Session
	calls *atomic.Int32
}

func (s *countingAppendLimitSession) AppendLimit() uint32 {
	s.calls.Add(1)
	return 64
}

// Adapted from Hebin Lv's emersion/go-imap#824. A session may need
// the logged-in user to determine the limit.
func TestAppendLimitAfterLogin(t *testing.T) {
	var calls atomic.Int32
	rc := dialSearchRev2Conn(t, imap.CapSet{imap.CapIMAP4rev1: {}}, func(s imapserver.Session) imapserver.Session {
		return &countingAppendLimitSession{Session: s, calls: &calls}
	})

	for _, cmd := range []string{"APPEND INBOX {128}", "APPEND INBOX {5+}\r\nhello"} {
		before := calls.Load()
		if tagged, n := rc.exchange(cmd); !strings.Contains(tagged, " BAD ") || n != 0 {
			t.Fatalf("%q: got %q and %d continuations, want BAD and none", cmd, tagged, n)
		}
		if n := calls.Load() - before; n != 0 {
			t.Errorf("%q: %d calls to AppendLimit before LOGIN, want none", cmd, n)
		}
		rc.requireInSync(cmd)
	}

	rc.do("LOGIN " + searchRev2Username + " " + searchRev2Password)
	if tagged, n := rc.exchange("APPEND INBOX {128}"); !strings.Contains(tagged, " NO [TOOBIG]") || n != 0 {
		t.Fatalf("oversized APPEND: got %q and %d continuations, want NO [TOOBIG] and none", tagged, n)
	}
	rc.requireInSync("rejected synchronizing literal")
}
