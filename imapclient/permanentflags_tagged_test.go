package imapclient_test

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/migadu/go-imap"
)

// A tagged reply is about the mailbox its command ran in: SELECT replies about
// the new one, and a command sent before SELECT about the previous one.
func TestTaggedPermanentFlagsOwner(t *testing.T) {
	c, done := newSelectIsolation307Peer(t, "IMAP4rev1", nil, func(br *bufio.Reader, conn net.Conn) error {
		tag, err := readSelectIsolation307Command(br)
		if err != nil {
			return err
		}
		if err := writeSelectIsolation307Data(conn, tag, 1, `\Seen`, `\Seen`); err != nil {
			return err
		}
		noopTag, err := readSelectIsolation307Command(br)
		if err != nil {
			return err
		}
		selectTag, err := readSelectIsolation307Command(br)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(conn, "%s OK [PERMANENTFLAGS (\\Deleted)] old mailbox\r\n* 0 EXISTS\r\n%s OK [PERMANENTFLAGS (\\Draft)] new mailbox\r\n", noopTag, selectTag)
		return err
	})
	if _, err := c.Select("Old", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	noop := c.Noop()
	data, err := c.Select("New", nil).Wait()
	if err != nil {
		t.Fatal(err)
	}
	if err := noop.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for name, flags := range map[string][]imap.Flag{"SelectData": data.PermanentFlags, "Mailbox": c.Mailbox().PermanentFlags} {
		if len(flags) != 1 || flags[0] != imap.FlagDraft {
			t.Errorf("%s.PermanentFlags = %v, want only \\Draft", name, flags)
		}
	}
}

// The status and text of a command must survive a malformed response code.
func TestTaggedPermanentFlagsMalformed(t *testing.T) {
	c, done := newSelectIsolation307Peer(t, "IMAP4rev1", nil, func(br *bufio.Reader, conn net.Conn) error {
		tag, err := readSelectIsolation307Command(br)
		if err != nil {
			return err
		}
		if err := writeSelectIsolation307Data(conn, tag, 1, `\Seen`, `\Seen`); err != nil {
			return err
		}
		tag, err = readSelectIsolation307Command(br)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(conn, "%s NO [PERMANENTFLAGS bogus] refused\r\n", tag); err != nil {
			return err
		}
		return finishSelectIsolation307Noop(br, conn)
	})
	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	var status *imap.Error
	if err := c.Noop().Wait(); !errors.As(err, &status) || status.Type != imap.StatusResponseTypeNo || status.Text != "refused" {
		t.Errorf("Noop() = %v, want NO refused", err)
	}
	if err := c.Noop().Wait(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if flags := c.Mailbox().PermanentFlags; len(flags) != 1 || flags[0] != imap.FlagSeen {
		t.Errorf("PermanentFlags = %v, want them unchanged", flags)
	}
}
