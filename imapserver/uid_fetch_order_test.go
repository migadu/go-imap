package imapserver_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapclient"
)

// Clients take the first FETCH response with a UID they asked for as the answer
// to UID FETCH. An unsolicited one for a flag change looks the same, so when it
// comes first, the client ends up with a message without a body.
func TestUIDFetchPrecedesQueuedFlagChanges(t *testing.T) {
	const (
		flag    = `STORE 2 +FLAGS (\Flagged)`
		flag3   = `STORE 3 +FLAGS (\Flagged)`
		del     = `STORE 1 +FLAGS.SILENT (\Deleted)`
		expunge = "EXPUNGE"
		deliver = "APPEND"
	)
	body := func(seqNum, uid int) string {
		return fmt.Sprintf("* %d FETCH (UID %d BODY[TEXT] {4}", seqNum, uid)
	}
	for _, tc := range []struct {
		name string
		peer []string // what another session does before UID FETCH
		uids imap.UIDSet
		want []string // untagged responses
	}{
		{"flags", []string{flag}, imap.UIDSetNum(2), []string{
			body(2, 2),
			`* 2 FETCH (UID 2 FLAGS (\flagged))`,
		}},
		{"flags-expunge", []string{flag, del, expunge}, imap.UIDSetNum(2), []string{
			body(2, 2),
			`* 2 FETCH (UID 2 FLAGS (\flagged))`,
			`* 1 FETCH (UID 1 FLAGS (\deleted))`,
			"* 1 EXPUNGE",
		}},
		{"flags-deliver", []string{flag, deliver}, imap.UIDSetNum(2, 4), []string{
			"* 4 EXISTS",
			body(2, 2),
			body(4, 4),
			`* 2 FETCH (UID 2 FLAGS (\flagged))`,
		}},
		{"deliver-flags", []string{deliver, `STORE 4 +FLAGS (\Flagged)`}, imap.UIDSetNum(4), []string{
			"* 4 EXISTS",
			body(4, 4),
			`* 4 FETCH (UID 4 FLAGS (\flagged))`,
		}},
		// EXPUNGE now comes before the flag changes: UID 3 becomes message 2,
		// and there is no message left to report the flags of UID 1 for.
		{"flags-expunge-deliver", []string{flag3, del, expunge, deliver}, imap.UIDSetNum(3, 4), []string{
			"* 1 EXPUNGE",
			"* 3 EXISTS",
			body(2, 3),
			body(3, 4),
			`* 2 FETCH (UID 3 FLAGS (\flagged))`,
		}},
		{"deliver-flags-expunge", []string{deliver, flag, del, expunge}, imap.UIDSetNum(2, 4), []string{
			"* 4 EXISTS",
			body(2, 2),
			body(4, 4),
			`* 2 FETCH (UID 2 FLAGS (\flagged))`,
			`* 1 FETCH (UID 1 FLAGS (\deleted))`,
			"* 1 EXPUNGE",
		}},
	} {
		runPeer := func(t *testing.T, peer *storeTestConn) {
			t.Helper()
			for i, cmd := range tc.peer {
				tag := fmt.Sprintf("p%d", i)
				if cmd == deliver {
					peer.appendMessage(tag)
				} else if r := peer.do(tag, cmd); !strings.Contains(r, tag+" OK") {
					t.Fatalf("%s: %q", cmd, r)
				}
			}
		}

		t.Run(tc.name+"/wire", func(t *testing.T) {
			c := newStoreTestConn(t, imap.CapSet{imap.CapIMAP4rev1: {}}, 3)
			runPeer(t, c.dialPeer())
			r := c.do("fetch", "UID FETCH "+tc.uids.String()+" BODY.PEEK[TEXT]")
			var got []string
			for _, line := range strings.Split(r, "\r\n") {
				if strings.HasPrefix(line, "* ") {
					got = append(got, line)
				}
			}
			if !slices.Equal(got, tc.want) || !strings.Contains(r, "fetch OK") {
				t.Errorf("got responses:\n%s\nwant:\n%s", r, strings.Join(tc.want, "\n"))
			}
		})

		t.Run(tc.name+"/client", func(t *testing.T) {
			peer := newStoreTestConn(t, imap.CapSet{imap.CapIMAP4rev1: {}}, 3)
			c, err := imapclient.DialInsecure(peer.addr, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err := c.Login("user", "pass").Wait(); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Select("INBOX", nil).Wait(); err != nil {
				t.Fatal(err)
			}
			runPeer(t, peer)

			section := &imap.FetchItemBodySection{Peek: true}
			msgs, err := c.Fetch(tc.uids, &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{section}}).Collect()
			if err != nil {
				t.Fatal(err)
			}
			var got []imap.UID
			for _, msg := range msgs {
				got = append(got, msg.UID)
				if len(msg.FindBodySection(section)) == 0 {
					t.Errorf("UID FETCH returned UID %v without its body", msg.UID)
				}
			}
			if want, _ := tc.uids.Nums(); !slices.Equal(got, want) {
				t.Errorf("got UIDs %v, want %v", got, want)
			}
		})
	}
}
