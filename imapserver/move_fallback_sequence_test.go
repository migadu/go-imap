package imapserver_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapclient"
)

// A peer expunges UID 1 while our client still sees 1, 2, 3. COPY 2
// copies UID 2, then reports EXPUNGE 1 before its tagged completion.
// At this point the same sequence number 2 denotes the unrelated UID 3.
// An unannounced append can likewise change the meaning of "*" after COPY.
func TestMoveFallbackAfterRenumbering(t *testing.T) {
	for _, tc := range []struct {
		name     string
		set      imap.NumSet
		appended bool
	}{
		{"expunge-seq", imap.SeqSetNum(2), false},
		{"expunge-uid", imap.UIDSetNum(2), false},
		{"append-star", imap.SeqSetNum(0), true},
		{"append-uid", imap.UIDSetNum(3), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapUIDPlus: {}}
			peer := newStoreTestConn(t, caps, 3)
			if r := peer.do("mk", "CREATE Archive"); !strings.Contains(r, "mk OK") {
				t.Fatal(r)
			}
			c, err := imapclient.DialInsecure(peer.addr, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err = c.Login("user", "pass").Wait(); err != nil {
				t.Fatal(err)
			}
			if data, err := c.Select("INBOX", nil).Wait(); err != nil || data.NumMessages != 3 {
				t.Fatalf("SELECT: %+v, %v", data, err)
			}
			unrelated, want := "3", "3"
			if tc.appended {
				peer.appendMessage("new")
				unrelated, want = "4", "1 2 4"
			} else {
				if r := peer.do("d", `STORE 1 +FLAGS.SILENT (\Deleted)`); !strings.Contains(r, "d OK") {
					t.Fatal(r)
				}
				if r := peer.do("x", "EXPUNGE"); !strings.Contains(r, "* 1 EXPUNGE") || !strings.Contains(r, "x OK") {
					t.Fatal(r)
				}
			}
			data, moveErr := c.Move(tc.set, "Archive").Wait()
			remaining := peer.do("ids", "UID SEARCH ALL")
			t.Logf("Move: %+v err=%v, INBOX after MOVE: %q", data, moveErr, remaining)
			_, tail, found := strings.Cut(remaining, "* SEARCH ")
			uids, _, _ := strings.Cut(tail, "\r\n")
			if !found || !strings.Contains(remaining, "ids OK") {
				t.Fatal(remaining)
			}
			if !slices.Contains(strings.Fields(uids), unrelated) {
				t.Fatalf("unrelated UID %s was lost: %q", unrelated, remaining)
			}
			if moveErr == nil && uids != want {
				t.Fatalf("successful MOVE left UIDs %q, want %q", uids, want)
			}
		})
	}
}
