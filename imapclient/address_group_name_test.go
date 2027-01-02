package imapclient

import (
	"bufio"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/internal/imapwire"
)

func TestReadAddressGroupName(t *testing.T) {
	for _, tc := range []struct {
		wire string
		want imap.Address
	}{
		{`(NIL NIL "=?utf-8?q?M=C3=BCller?=" NIL)`, imap.Address{Mailbox: "Müller"}},
		{`(NIL NIL "=?iso-8859-1?q?Caf=E9?= team" NIL)`, imap.Address{Mailbox: "Café team"}},
		{`(NIL NIL "=?utf-8?q?literal?=" "domain")`, imap.Address{Mailbox: "=?utf-8?q?literal?=", Host: "domain"}},
		{`(NIL NIL NIL NIL)`, imap.Address{}},
		// Bad encoded words must not turn a group start into an end or non-text.
		{`(NIL NIL "=?utf-8?b??=" NIL)`, imap.Address{Mailbox: "=?utf-8?b??="}},
		{`(NIL NIL "=?utf-8?q?=00?=" NIL)`, imap.Address{Mailbox: "=?utf-8?q?=00?="}},
		{`(NIL NIL "=?utf-8?q?=ff?=" NIL)`, imap.Address{Mailbox: "=?utf-8?q?=ff?="}},
	} {
		dec := imapwire.NewDecoder(bufio.NewReader(strings.NewReader(tc.wire)), imapwire.ConnSideClient)
		got, err := readAddress(dec, &Options{})
		if err != nil || *got != tc.want {
			t.Errorf("readAddress(%q) = %+v, %v, want %+v", tc.wire, got, err, tc.want)
		}
	}
}
