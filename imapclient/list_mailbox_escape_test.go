package imapclient_test

import (
	"slices"
	"testing"

	"github.com/migadu/go-imap"
)

// Ali Turkey's emersion/go-imap#828 points out how a malformed escape
// changes a mailbox name. On the client the same error can turn two
// different LIST responses into the same mailbox.
func TestListKeepsInvalidMailboxEscape(t *testing.T) {
	c := newCodeServer(t, `* LIST () "/" "anb"`+"\r\n"+`* LIST () "/" "a\nb"`+"\r\n")
	c.SetStateForTest(imap.ConnStateAuthenticated)
	boxes, err := c.List("", "*", nil).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if len(boxes) != 2 || boxes[0].Mailbox != "anb" || boxes[1].Mailbox != `a\nb` {
		t.Errorf("LIST returned %v, want two different mailboxes", mailboxNames(boxes))
	}
}

// A server whose hierarchy delimiter is a backslash may forget to escape it in
// mailbox names. One such name must not prevent access to the others, and must
// match the name the client uses in commands.
func TestUnescapedBackslashDelimiter(t *testing.T) {
	c := newCodeServer(t, `* LIST () "\\" INBOX`+"\r\n"+
		`* LIST () "\\" "INBOX\Sent Items"`+"\r\n"+
		`* LIST () "\\" "INBOX\\Drafts"`+"\r\n"+
		`* STATUS "INBOX\Sent Items" (MESSAGES 7)`+"\r\n")
	c.SetStateForTest(imap.ConnStateAuthenticated)
	boxes, err := c.List("", "*", nil).Collect()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"INBOX", `INBOX\Drafts`, `INBOX\Sent Items`} // sorted
	if got := mailboxNames(boxes); !slices.Equal(got, want) {
		t.Errorf("LIST returned %q, want %q", got, want)
	}
	status, err := c.Status(`INBOX\Sent Items`, &imap.StatusOptions{NumMessages: true}).Wait()
	if err != nil {
		t.Fatal(err)
	}
	if status.NumMessages == nil || *status.NumMessages != 7 {
		t.Errorf("STATUS returned %+v, want 7 messages", status)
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
