package imapserver

import (
	"slices"
	"testing"

	"github.com/emersion/go-message/textproto"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/internal/imapwire"
)

// Adapted from yuwk (@ump45nose), emersion/go-imap#833 (87f19e1).
func TestExtractEnvelopeToGroups(t *testing.T) {
	tests := []struct {
		name string
		to   string
		want []imap.Address
	}{
		{
			name: "group with members",
			to:   "group: g1@d1.org, g2@d2.org;",
			want: []imap.Address{
				{Mailbox: "group"},
				{Mailbox: "g1", Host: "d1.org"},
				{Mailbox: "g2", Host: "d2.org"},
				{},
			},
		},
		{
			name: "empty group",
			to:   "group:;",
			want: []imap.Address{
				{Mailbox: "group"},
				{},
			},
		},
		{
			name: "group followed by mailbox",
			to:   "group: g1@d1.org;, other@example.org",
			want: []imap.Address{
				{Mailbox: "group"},
				{Mailbox: "g1", Host: "d1.org"},
				{},
				{Mailbox: "other", Host: "example.org"},
			},
		},
		{
			name: "quoted group name with colon",
			to:   `"My: Group": g1@d1.org;`,
			want: []imap.Address{
				{Mailbox: "My: Group"},
				{Mailbox: "g1", Host: "d1.org"},
				{},
			},
		},
		{
			name: "named member inside group",
			to:   "Team: Jane Doe <jane@example.org>;",
			want: []imap.Address{
				{Mailbox: "Team"},
				{Name: "Jane Doe", Mailbox: "jane", Host: "example.org"},
				{},
			},
		},
		{
			name: "escaped quote in group name",
			to:   `"a \"b\" c": g1@d1.org;`,
			want: []imap.Address{
				{Mailbox: `a "b" c`},
				{Mailbox: "g1", Host: "d1.org"},
				{},
			},
		},
		{
			name: "encoded-word group name",
			to:   "=?utf-8?q?M=C3=BCller?=: g1@d1.org;",
			want: []imap.Address{
				{Mailbox: "Müller"},
				{Mailbox: "g1", Host: "d1.org"},
				{},
			},
		},
		{
			name: "plain address list",
			to:   "Jane Doe <jane@example.org>, bob@example.org",
			want: []imap.Address{
				{Name: "Jane Doe", Mailbox: "jane", Host: "example.org"},
				{Mailbox: "bob", Host: "example.org"},
			},
		},
		{
			name: "comment with comma",
			to:   "jane@example.org (Doe, Jane), bob@example.org",
			want: []imap.Address{
				{Name: "Doe, Jane", Mailbox: "jane", Host: "example.org"},
				{Mailbox: "bob", Host: "example.org"},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			header := textproto.Header{}
			header.Set("To", test.to)
			got := ExtractEnvelope(header).To
			if !slices.Equal(got, test.want) {
				t.Errorf("To = %#v, want %#v", got, test.want)
			}
		})
	}
}

// Adapted from yuwk's emersion/go-imap#833. Keep the adjacent address
// records of RFC 9051 §9 and verify that encoding happens on output.
func TestWriteAddressListGroupMarkers(t *testing.T) {
	for _, tc := range []struct{ name, wire string }{
		{"group", "group"},
		{"Café list", "=?utf-8?q?Caf=C3=A9_list?="},
		{"Café team", "=?utf-8?q?Caf=C3=A9_team?="},
		{"\u00a0Team\u00a0", "=?utf-8?q?=C2=A0Team=C2=A0?="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := []imap.Address{{Mailbox: tc.name}, {Mailbox: "g1", Host: "d1.org"}, {}}
			got := encodeForTest(func(enc *imapwire.Encoder) { writeAddressList(enc, list) })
			want := `((NIL NIL "` + tc.wire + `" NIL)(NIL NIL "g1" "d1.org")(NIL NIL NIL NIL))`
			if got != want {
				t.Errorf("encoded address list = %q, want %q", got, want)
			}
			if list[0].Mailbox != tc.name {
				t.Errorf("writing changed group name to %q", list[0].Mailbox)
			}
		})
	}
}
