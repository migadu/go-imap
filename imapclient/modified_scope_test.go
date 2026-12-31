package imapclient_test

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapclient"
)

// newModifiedPeer checks the command on the wire and supplies its tagged reply.
func newModifiedPeer(t *testing.T, want, reply string) *imapclient.Client {
	t.Helper()
	c, done := newSelectIsolation307Peer(t, "IMAP4rev1 CONDSTORE", nil, func(br *bufio.Reader, conn net.Conn) error {
		defer conn.Close()
		line, err := br.ReadString('\n')
		if err != nil {
			return err
		}
		tag, cmd, ok := strings.Cut(strings.TrimSuffix(line, "\r\n"), " ")
		if !ok || cmd != want {
			return fmt.Errorf("got %q, want tagged %q", line, want)
		}
		_, err = fmt.Fprintf(conn, "%s %s\r\n", tag, reply)
		return err
	})
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return c
}

// Rod Boev's emersion/go-imap#829 distinguishes STORE from FETCH.
// Modified also promises nil for a STORE without UNCHANGEDSINCE.
func TestModifiedOnlyForConditionalStore(t *testing.T) {
	seq, uid := imap.SeqSetNum(7), imap.UIDSetNum(7)
	for _, tc := range []struct {
		name, command string
		set           imap.NumSet
		fetch         bool
		options       *imap.StoreOptions
		wantModified  bool
	}{
		{"FETCH", "FETCH 7 (FLAGS)", seq, true, nil, false},
		{"UID FETCH", "UID FETCH 7 (UID FLAGS)", uid, true, nil, false},
		{"STORE", `STORE 7 +FLAGS (\Deleted)`, seq, false, nil, false},
		{"UID STORE", `UID STORE 7 +FLAGS (\Deleted)`, uid, false, nil, false},
		{"empty options", `UID STORE 7 +FLAGS (\Deleted)`, uid, false, &imap.StoreOptions{}, false},
		{"conditional", `UID STORE 7 (UNCHANGEDSINCE 42) +FLAGS (\Deleted)`, uid, false, &imap.StoreOptions{UnchangedSince: 42}, true},
		{"explicit zero", `UID STORE 7 (UNCHANGEDSINCE 0) +FLAGS (\Deleted)`, uid, false, &imap.StoreOptions{UnchangedSinceSet: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newModifiedPeer(t, tc.command, "OK [MODIFIED 7] done")
			var cmd *imapclient.FetchCommand
			if tc.fetch {
				cmd = c.Fetch(tc.set, &imap.FetchOptions{Flags: true})
			} else {
				cmd = c.Store(tc.set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}}, tc.options)
			}
			if err := cmd.Close(); err != nil {
				t.Fatal(err)
			}
			if got := cmd.Modified(); tc.wantModified {
				if uids, ok := got.(imap.UIDSet); !ok || uids.String() != "7" {
					t.Errorf("Modified() = %T %v, want UID 7", got, got)
				}
			} else if got != nil {
				t.Errorf("Modified() = %T %v, want nil", got, got)
			}
		})
	}
}
