package imapclient_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapclient"
)

// Adapted from yuwk (@ump45nose), emersion/go-imap#833 (87f19e1).
// Check the decoded name as well as the group boundaries after APPEND and FETCH.
func TestFetchEnvelopeAddressGroup(t *testing.T) {
	for _, tc := range []struct{ name, phrase, want string }{
		{"ASCII", "group", "group"},
		{"encoded word", "=?utf-8?q?M=C3=BCller?=", "Müller"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := newClientServerPair(t, imap.ConnStateSelected)
			defer server.Close()
			defer client.Close()
			checkFetchEnvelopeGroup(t, client, 2, tc.phrase, tc.want)
		})
	}
}

func TestFetchEnvelopeLiteralGroupName(t *testing.T) {
	// Exercise our own writer. Some servers remove the quotes without
	// distinguishing the literal text from an actual encoded word.
	conn, server := newMemClientServerPair(t)
	defer server.Close()
	client := imapclient.New(conn, nil)
	defer client.Close()
	if err := client.Login(testUsername, testPassword).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	literal := `=?utf-8?q?literal?=  =?utf-8?q?two?= ` + strings.Repeat("x", 60)
	checkFetchEnvelopeGroup(t, client, 1, `"`+literal+`"`, literal)
}

func checkFetchEnvelopeGroup(t *testing.T, client *imapclient.Client, seqNum uint32, phrase, want string) {
	t.Helper()
	raw := "From: Jane Doe <jane@example.org>\r\nTo: " + phrase + ": g1@d1.org, g2@d2.org;\r\n\r\nBody"
	cmd := client.Append("INBOX", int64(len(raw)), nil)
	if _, err := cmd.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	messages, err := client.Fetch(imap.SeqSetNum(seqNum), &imap.FetchOptions{Envelope: true}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || messages[0].Envelope == nil {
		t.Fatalf("expected one envelope, got %v", messages)
	}
	wantTo := []imap.Address{{Mailbox: want}, {Mailbox: "g1", Host: "d1.org"}, {Mailbox: "g2", Host: "d2.org"}, {}}
	if got := messages[0].Envelope.To; !slices.Equal(got, wantTo) {
		t.Errorf("To = %#v, want %#v", got, wantTo)
	}
}
