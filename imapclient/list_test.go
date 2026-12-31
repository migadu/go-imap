package imapclient_test

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"reflect"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
	"github.com/migadu/go-imap/imapserver/imapmemserver"
)

func TestList(t *testing.T) {
	client, server := newClientServerPair(t, imap.ConnStateAuthenticated)
	defer client.Close()
	defer server.Close()

	options := imap.ListOptions{
		ReturnStatus: &imap.StatusOptions{
			NumMessages: true,
		},
	}
	mailboxes, err := client.List("", "%", &options).Collect()
	if err != nil {
		t.Fatalf("List() = %v", err)
	}

	if len(mailboxes) != 1 {
		t.Fatalf("List() returned %v mailboxes, want 1", len(mailboxes))
	}
	mbox := mailboxes[0]

	wantNumMessages := uint32(1)
	want := &imap.ListData{
		Delim:   '/',
		Mailbox: "INBOX",
		Status: &imap.StatusData{
			Mailbox:     "INBOX",
			NumMessages: &wantNumMessages,
		},
	}
	if !reflect.DeepEqual(mbox, want) {
		t.Errorf("got %#v but want %#v", mbox, want)
	}
}

// From fox.cpp, emersion/go-imap#814, 454b215.
func TestListDelimiterOnly(t *testing.T) {
	client, server := newClientServerPair(t, imap.ConnStateAuthenticated)
	defer client.Close()
	defer server.Close()

	mailboxes, err := client.List("", "", nil).Collect()
	if err != nil {
		t.Fatalf("List() = %v", err)
	}

	if len(mailboxes) != 1 {
		t.Fatalf("List() returned %v mailboxes, want 1", len(mailboxes))
	}
	mbox := mailboxes[0]

	want := &imap.ListData{
		Delim:   '/',
		Mailbox: "",
		Attrs:   []imap.MailboxAttr{imap.MailboxAttrNoSelect},
	}
	if !reflect.DeepEqual(mbox, want) {
		t.Errorf("got %#v but want %#v", mbox, want)
	}
}

// TestListExtendedDataItemGating tests that extended data items (CHILDINFO, OLDNAME)
// are only sent when appropriate according to RFC 5258.
func TestListExtendedDataItemGating(t *testing.T) {
	tests := []struct {
		name           string
		setupMailboxes func(*imapmemserver.User)
		command        string
		wantCHILDINFO  bool
		wantOLDNAME    bool
		description    string
	}{
		{
			name: "plain LIST should not send CHILDINFO",
			setupMailboxes: func(user *imapmemserver.User) {
				user.Create(context.Background(), "Parent", nil)
				user.Create(context.Background(), "Parent/Child", nil)
				user.Subscribe(context.Background(), "Parent/Child")
			},
			command:       `tag1 LIST "" "*"`,
			wantCHILDINFO: false,
			description:   "RFC 5258 §3.5: CHILDINFO MUST NOT be returned unless RECURSIVEMATCH is specified",
		},
		{
			name: "LIST with RETURN (CHILDREN) should not send CHILDINFO",
			setupMailboxes: func(user *imapmemserver.User) {
				user.Create(context.Background(), "Parent", nil)
				user.Create(context.Background(), "Parent/Child", nil)
			},
			command:       `tag2 LIST "" "*" RETURN (CHILDREN)`,
			wantCHILDINFO: false,
			description:   "RETURN (CHILDREN) controls attributes, not CHILDINFO extended data item",
		},
		{
			name: "LIST with RECURSIVEMATCH allows CHILDINFO",
			setupMailboxes: func(user *imapmemserver.User) {
				user.Create(context.Background(), "Parent", nil)
				user.Create(context.Background(), "Parent/Child", nil)
				user.Subscribe(context.Background(), "Parent")
				user.Subscribe(context.Background(), "Parent/Child")
			},
			command:       `tag3 LIST (SUBSCRIBED RECURSIVEMATCH) "" "*"`,
			wantCHILDINFO: false, // In-memory server doesn't generate CHILDINFO, but it's allowed
			description:   "RFC 5258 §3.5: CHILDINFO can be returned when RECURSIVEMATCH is specified",
		},
		{
			name: "plain LIST should not send OLDNAME",
			setupMailboxes: func(user *imapmemserver.User) {
				user.Create(context.Background(), "INBOX", nil)
			},
			command:     `tag4 LIST "" "INBOX"`,
			wantOLDNAME: false,
			description: "RFC 5258 §3: extended data items require LIST-EXTENDED syntax",
		},
		{
			name: "LSUB should not send extended data items",
			setupMailboxes: func(user *imapmemserver.User) {
				user.Create(context.Background(), "INBOX", nil)
				user.Subscribe(context.Background(), "INBOX")
			},
			command:       `tag5 LSUB "" "*"`,
			wantCHILDINFO: false,
			wantOLDNAME:   false,
			description:   "LSUB is not LIST-EXTENDED",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a custom server with mailboxes
			memServer := imapmemserver.New()
			user := imapmemserver.NewUser(testUsername, testPassword)
			tt.setupMailboxes(user)
			memServer.AddUser(user)

			server := imapserver.New(&imapserver.Options{
				NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
					return memServer.NewSession(), nil, nil
				},
				// The commands use LIST-EXTENDED syntax, which needs the capability.
				Caps:         imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapListExtended: {}},
				InsecureAuth: true,
			})

			// Create listener
			ln, err := net.Listen("tcp", "localhost:0")
			if err != nil {
				t.Fatalf("net.Listen() = %v", err)
			}
			defer ln.Close()

			// Start server
			go server.Serve(ln)

			// Connect to server
			conn, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatalf("net.Dial() = %v", err)
			}
			defer conn.Close()

			scanner := bufio.NewScanner(conn)

			// Read greeting
			if !scanner.Scan() {
				t.Fatalf("failed to read greeting: %v", scanner.Err())
			}

			// Login
			fmt.Fprintf(conn, "a001 LOGIN %s %s\r\n", testUsername, testPassword)
			for scanner.Scan() {
				line := scanner.Text()
				if strings.HasPrefix(line, "a001 ") {
					break
				}
			}

			// Send test command
			fmt.Fprintf(conn, "%s\r\n", tt.command)

			// Read responses
			foundCHILDINFO := false
			foundOLDNAME := false
			for scanner.Scan() {
				line := scanner.Text()

				if strings.Contains(line, "CHILDINFO") {
					foundCHILDINFO = true
				}
				if strings.Contains(line, "OLDNAME") {
					foundOLDNAME = true
				}

				// Check if this is the tagged completion response
				if strings.HasPrefix(line, "tag") && strings.Contains(line, " OK ") {
					break
				}
			}

			if foundCHILDINFO != tt.wantCHILDINFO {
				t.Errorf("%s: got CHILDINFO=%v, want %v", tt.description, foundCHILDINFO, tt.wantCHILDINFO)
			}
			if foundOLDNAME != tt.wantOLDNAME {
				t.Errorf("%s: got OLDNAME=%v, want %v", tt.description, foundOLDNAME, tt.wantOLDNAME)
			}
		})
	}
}

// TestSelectNoExtendedDataItems tests that SELECT responses don't include
// extended LIST data items even if the mailbox data has them.
func TestSelectNoExtendedDataItems(t *testing.T) {
	// Create a custom server
	memServer := imapmemserver.New()
	user := imapmemserver.NewUser(testUsername, testPassword)
	user.Create(context.Background(), "INBOX", nil)
	memServer.AddUser(user)

	server := imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return memServer.NewSession(), nil, nil
		},
		InsecureAuth: true,
	})

	// Create listener
	ln, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("net.Listen() = %v", err)
	}
	defer ln.Close()

	// Start server
	go server.Serve(ln)

	// Connect to server
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial() = %v", err)
	}
	defer conn.Close()

	scanner := bufio.NewScanner(conn)

	// Read greeting
	if !scanner.Scan() {
		t.Fatalf("failed to read greeting: %v", scanner.Err())
	}

	// Login
	fmt.Fprintf(conn, "a001 LOGIN %s %s\r\n", testUsername, testPassword)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "a001 ") {
			break
		}
	}

	// SELECT INBOX
	fmt.Fprintf(conn, "a002 SELECT INBOX\r\n")

	foundCHILDINFO := false
	foundOLDNAME := false
	for scanner.Scan() {
		line := scanner.Text()

		if strings.Contains(line, "CHILDINFO") {
			foundCHILDINFO = true
		}
		if strings.Contains(line, "OLDNAME") {
			foundOLDNAME = true
		}

		if strings.HasPrefix(line, "a002 ") && strings.Contains(line, " OK ") {
			break
		}
	}

	if foundCHILDINFO {
		t.Error("SELECT response should not include CHILDINFO extended data item")
	}
	if foundOLDNAME {
		t.Error("SELECT response should not include OLDNAME extended data item")
	}
}

// TestListExtendedVsPlain tests the difference between plain LIST and LIST-EXTENDED
func TestListExtendedVsPlain(t *testing.T) {
	client, server := newClientServerPair(t, imap.ConnStateAuthenticated)
	defer client.Close()
	defer server.Close()

	// Plain LIST (no options) - should work and not error
	plainMailboxes, err := client.List("", "*", nil).Collect()
	if err != nil {
		t.Fatalf("Plain List() failed: %v", err)
	}
	if len(plainMailboxes) == 0 {
		t.Error("Expected at least one mailbox from plain LIST")
	}

	// LIST-EXTENDED with RETURN (CHILDREN) - should work
	extendedOptions := &imap.ListOptions{
		ReturnChildren: true,
	}
	extendedMailboxes, err := client.List("", "*", extendedOptions).Collect()
	if err != nil {
		t.Fatalf("Extended List() with RETURN (CHILDREN) failed: %v", err)
	}
	if len(extendedMailboxes) == 0 {
		t.Error("Expected at least one mailbox from LIST-EXTENDED")
	}

	// Verify both return the same mailboxes (though attributes may differ)
	if len(plainMailboxes) != len(extendedMailboxes) {
		t.Errorf("Plain LIST returned %d mailboxes, but LIST-EXTENDED returned %d",
			len(plainMailboxes), len(extendedMailboxes))
	}
}

func TestListReturnMetadata(t *testing.T) {
	client, server := newClientServerPair(t, imap.ConnStateAuthenticated)
	defer client.Close()
	defer server.Close()

	if !client.Caps().Has(imap.CapMetadata) {
		t.Skip("server doesn't support METADATA")
	}

	// Set some metadata
	val1 := []byte("test value 1")
	val2 := []byte("test value 2")
	err := client.SetMetadata("INBOX", map[string]*[]byte{
		"/private/comment": &val1,
		"/shared/comment":  &val2,
	}).Wait()
	if err != nil {
		t.Fatalf("SetMetadata() = %v", err)
	}

	// Request list with RETURN (METADATA)
	options := imap.ListOptions{
		ReturnMetadata: []string{"/private/comment"},
	}
	mailboxes, err := client.List("", "INBOX", &options).Collect()
	if err != nil {
		t.Fatalf("List() = %v", err)
	}

	if len(mailboxes) != 1 {
		t.Fatalf("List() returned %v mailboxes, want 1", len(mailboxes))
	}
	mbox := mailboxes[0]

	if mbox.Metadata == nil {
		t.Fatal("List() returned mailbox without metadata")
	}
	if len(mbox.Metadata.Entries) != 1 {
		t.Errorf("got %v metadata entries, want 1", len(mbox.Metadata.Entries))
	}
	if string(*mbox.Metadata.Entries["/private/comment"]) != "test value 1" {
		t.Errorf("got metadata value %q, want %q", *mbox.Metadata.Entries["/private/comment"], "test value 1")
	}

	// Request list with RETURN (METADATA) (no args -> all metadata)
	optionsAll := imap.ListOptions{
		ReturnMetadata: []string{},
	}
	mailboxesAll, err := client.List("", "INBOX", &optionsAll).Collect()
	if err != nil {
		t.Fatalf("List() = %v", err)
	}
	mboxAll := mailboxesAll[0]
	if mboxAll.Metadata == nil || len(mboxAll.Metadata.Entries) != 2 {
		t.Fatalf("List() did not return all metadata")
	}
}

// TestListMatchesOwnResponses checks the forms whose LIST responses must be
// attributed to the command rather than treated as unsolicited: a
// case-insensitive INBOX, a non-empty reference, and the empty mailbox name of
// RFC 9051 section 6.3.9.
func TestListMatchesOwnResponses(t *testing.T) {
	client, server := newClientServerPair(t, imap.ConnStateAuthenticated)
	defer client.Close()
	defer server.Close()

	if err := client.Create("INBOX/Sub", nil).Wait(); err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if err := client.Create("inboxfoo", nil).Wait(); err != nil {
		t.Fatalf("Create() = %v", err)
	}

	for _, tc := range []struct {
		name    string
		ref     string
		pattern string
		want    int
	}{
		{name: "LowercaseInboxPattern", ref: "", pattern: "inbox", want: 1},
		{name: "UppercaseInboxPattern", ref: "", pattern: "INBOX", want: 1},
		{name: "LowercaseInboxRef", ref: "inbox", pattern: "%", want: 1},
		{name: "UppercaseInboxRef", ref: "INBOX", pattern: "%", want: 1},
		{name: "EmptyMailboxName", ref: "INBOX", pattern: "", want: 1},
		// Only a whole "INBOX" is canonicalized, so a mailbox that merely
		// starts with those letters must not be rewritten.
		{name: "InboxPrefixedName", ref: "", pattern: "inboxfoo", want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mailboxes, err := client.List(tc.ref, tc.pattern, nil).Collect()
			if err != nil {
				t.Fatalf("List(%q, %q) = %v", tc.ref, tc.pattern, err)
			}
			if len(mailboxes) != tc.want {
				t.Errorf("List(%q, %q) returned %v mailboxes, want %v", tc.ref, tc.pattern, len(mailboxes), tc.want)
			}
		})
	}
}
