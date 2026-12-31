package imapclient_test

import (
	"errors"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/internal/imapwire"
)

// Ali Turkey's emersion/go-imap#828 points out how a malformed escape
// changes a mailbox name. On the client the same error can turn two
// different LIST responses into the same mailbox.
func TestListRejectsInvalidMailboxEscape(t *testing.T) {
	c := newCodeServer(t, `* LIST () "/" "anb"`+"\r\n"+`* LIST () "/" "a\nb"`+"\r\n")
	c.SetStateForTest(imap.ConnStateAuthenticated)
	boxes, err := c.List("", "*", nil).Collect()
	if len(boxes) > 1 {
		t.Errorf("LIST returned %q and %q, want only the first mailbox", boxes[0].Mailbox, boxes[1].Mailbox)
	} else if len(boxes) != 1 || boxes[0].Mailbox != "anb" {
		t.Errorf("LIST did not return the valid first mailbox")
	}
	var decErr *imapwire.DecoderExpectError
	if !errors.As(err, &decErr) {
		t.Errorf("LIST error = %v, want a decoding error", err)
	}
}

func TestListMailboxValidEscapes(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`"a\\nb"`, `a\nb`},
		{`"a\"b"`, `a"b`},
		{"{4}\r\n" + `a\nb`, `a\nb`},
		{"a]b", "a]b"},
	} {
		c := newCodeServer(t, `* LIST () "/" `+tc.input+"\r\n")
		c.SetStateForTest(imap.ConnStateAuthenticated)
		boxes, err := c.List("", "*", nil).Collect()
		if err != nil || len(boxes) != 1 || boxes[0].Mailbox != tc.want {
			t.Errorf("LIST %q = %v, %v, want mailbox %q", tc.input, boxes, err, tc.want)
		}
	}
}

// An ID field is advisory. Preserve tolerance of nonconforming servers.
func TestIDRetainsQuotedEscapeTolerance(t *testing.T) {
	c := newCodeServer(t, `* ID ("name" "a\nb")`+"\r\n")
	data, err := c.ID(nil).Wait()
	if err != nil || data.Name != "anb" {
		t.Errorf("ID() = %+v, %v, want name anb", data, err)
	}
}
