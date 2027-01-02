package imapclient_test

import (
	"bufio"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapclient"
)

// newOverEscapeServer starts a server which advertises caps in its greeting
// and answers each command with the lines given for its name, followed by a
// tagged OK. It returns a connected client in the authenticated state.
func newOverEscapeServer(t *testing.T, caps string, responses map[string]string) *imapclient.Client {
	t.Helper()

	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { clientConn.Close() })

	go func() {
		defer serverConn.Close()
		br := bufio.NewReader(serverConn)
		io.WriteString(serverConn, "* OK [CAPABILITY "+caps+"] ready\r\n")
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			io.WriteString(serverConn, responses[strings.ToUpper(fields[1])])
			io.WriteString(serverConn, fields[0]+" OK completed\r\n")
		}
	}()

	client := imapclient.New(clientConn, nil)
	t.Cleanup(func() { client.Close() })
	if err := client.WaitGreeting(); err != nil {
		t.Fatalf("WaitGreeting() = %v", err)
	}
	client.SetStateForTest(imap.ConnStateAuthenticated)
	return client
}

// The server advertises IMAP4rev1 only, so mailbox names are decoded from
// Modified UTF-7. It escapes the "&" and the "-" of the shift sequence, which
// RFC 9051 §9 does not allow. Without the backslashes the name is
// "Entw&APw-rfe", which decodes to "Entwürfe". Anything else would end the
// connection at the LIST response, or leave the STATUS response unmatched.
func TestClientOverEscapedMailbox_IMAP4rev1_mUTF7(t *testing.T) {
	c := newOverEscapeServer(t, "IMAP4rev1", map[string]string{
		"LIST":   `* LIST (\HasNoChildren) "/" "Entw\&APw\-rfe"` + "\r\n",
		"STATUS": `* STATUS "Entw\&APw\-rfe" (MESSAGES 3)` + "\r\n",
	})

	mailboxes, err := c.List("", "*", nil).Collect()
	if err != nil {
		t.Fatalf("List() failed: %v", err)
	}
	if len(mailboxes) != 1 || mailboxes[0].Mailbox != "Entwürfe" {
		t.Fatalf("List() = %+v, want single mailbox %q", mailboxes, "Entwürfe")
	}

	status, err := c.Status("Entwürfe", &imap.StatusOptions{NumMessages: true}).Wait()
	if err != nil {
		t.Fatalf("Status() failed: %v", err)
	}
	if status.NumMessages == nil || *status.NumMessages != 3 {
		t.Fatalf("Status().NumMessages = %v, want 3", status.NumMessages)
	}
}

// The server advertises IMAP4rev2, so mailbox names are UTF-8. It escapes an
// apostrophe. Without the backslash the name is "Foo's" and matches the
// mailbox the client asked about. Otherwise Status would return empty data
// without an error.
func TestClientOverEscapedMailbox_IMAP4rev2(t *testing.T) {
	c := newOverEscapeServer(t, "IMAP4rev2", map[string]string{
		"STATUS": `* STATUS "Foo\'s" (MESSAGES 7)` + "\r\n",
	})

	status, err := c.Status("Foo's", &imap.StatusOptions{NumMessages: true}).Wait()
	if err != nil {
		t.Fatalf("Status() failed: %v", err)
	}
	if status.NumMessages == nil || *status.NumMessages != 7 {
		t.Fatalf("Status().NumMessages = %v, want 7", status.NumMessages)
	}
}
