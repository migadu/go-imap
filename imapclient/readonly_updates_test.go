package imapclient_test

import (
	"bufio"
	"fmt"
	"net"
	"testing"

	"github.com/migadu/go-imap"
)

func TestReadOnlyPermanentFlagsUpdate(t *testing.T) {
	for _, tagged := range []bool{false, true} {
		t.Run(fmt.Sprintf("tagged=%v", tagged), func(t *testing.T) {
			c, done := newSelectIsolation307Peer(t, "IMAP4rev1 CONDSTORE", nil, func(br *bufio.Reader, conn net.Conn) error {
				tag, err := readSelectIsolation307Command(br)
				if err != nil {
					return err
				}
				if err := writeSelectIsolation307DataAccess(conn, tag, 1, "\\Seen", "\\Seen", "READ-ONLY"); err != nil {
					return err
				}
				tag, err = readSelectIsolation307Command(br)
				if err != nil {
					return err
				}
				if tagged {
					_, err = fmt.Fprintf(conn, "%s OK [PERMANENTFLAGS ()] permissions changed\r\n", tag)
				} else {
					_, err = fmt.Fprintf(conn, "* OK [PERMANENTFLAGS ()] permissions changed\r\n%s OK done\r\n", tag)
				}
				return err
			})
			if _, err := c.Select("INBOX", nil).Wait(); err != nil {
				t.Fatal(err)
			}
			snap := c.Mailbox()
			if !snap.ReadOnly || len(snap.PermanentFlags) != 1 || snap.PermanentFlags[0] != imap.FlagSeen {
				t.Fatalf("incorrect initial mailbox %v", snap)
			}
			if err := c.Noop().Wait(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if got := c.Mailbox(); !got.ReadOnly || got.PermanentFlags == nil || len(got.PermanentFlags) != 0 {
				t.Fatalf("got %+v, want READ-ONLY with empty permanent flags", got)
			}
			if len(snap.PermanentFlags) != 1 {
				t.Error("previous snapshot changed")
			}
		})
	}
}

func TestMoveFallbackAfterExamine(t *testing.T) {
	for _, set := range []imap.NumSet{imap.SeqSetNum(1), imap.UIDSetNum(1)} {
		t.Run(fmt.Sprintf("%T", set), func(t *testing.T) {
			c := newMoveFallbackClient(t)
			sel, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait()
			if err != nil || !sel.ReadOnly {
				t.Fatalf("EXAMINE: %+v %v", sel, err)
			}
			for tries := 1; tries <= 2; tries++ {
				if _, err := c.Move(set, "Archive").Wait(); err == nil {
					t.Fatal("MOVE from EXAMINE succeeded")
				} else {
					t.Logf("move %d: %v", tries, err)
				}
				if n := moveMessageCount(t, c, "INBOX"); n != 1 {
					t.Fatalf("INBOX %d want 1", n)
				}
				if n := moveMessageCount(t, c, "Archive"); n != 0 {
					t.Errorf("after failed attempt %d Archive %d want 0", tries, n)
				}
			}
		})
	}
}
