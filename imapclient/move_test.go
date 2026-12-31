package imapclient_test

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapclient"
	"github.com/migadu/go-imap/imapserver"
	"github.com/migadu/go-imap/imapserver/imapmemserver"
)

// newMoveFallbackClient returns a client connected to a server which doesn't
// support MOVE. INBOX is selected and contains a single message.
func newMoveFallbackClient(t *testing.T) *imapclient.Client {
	t.Helper()
	return newMoveFallbackClientWrapped(t, func(sess imapserver.Session) imapserver.Session { return sess })
}

// newMoveFallbackClientWrapped is newMoveFallbackClient with a hook to alter
// the server's session.
func newMoveFallbackClientWrapped(t *testing.T, wrap func(imapserver.Session) imapserver.Session) *imapclient.Client {
	t.Helper()
	user := imapmemserver.NewUser(testUsername, testPassword)
	for _, name := range []string{"INBOX", "Archive"} {
		if err := user.Create(t.Context(), name, nil); err != nil {
			t.Fatalf("Create(%q) = %v", name, err)
		}
	}
	memServer := imapmemserver.New()
	memServer.AddUser(user)

	server := imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return wrap(memServer.NewSession()), nil, nil
		},
		InsecureAuth: true,
		Caps: imap.CapSet{
			imap.CapIMAP4rev1: {},
			imap.CapUIDPlus:   {},
		},
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() = %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go server.Serve(ln)
	t.Cleanup(func() { server.Close() })

	client, err := imapclient.DialInsecure(ln.Addr().String(), nil)
	if err != nil {
		t.Fatalf("DialInsecure() = %v", err)
	}
	t.Cleanup(func() { client.Close() })

	if err := client.Login(testUsername, testPassword).Wait(); err != nil {
		t.Fatalf("Login().Wait() = %v", err)
	}

	appendCmd := client.Append("INBOX", int64(len(simpleRawMessage)), nil)
	if _, err := appendCmd.Write([]byte(simpleRawMessage)); err != nil {
		t.Fatal(err)
	}
	if err := appendCmd.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := appendCmd.Wait(); err != nil {
		t.Fatalf("Append().Wait() = %v", err)
	}
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatalf("Select().Wait() = %v", err)
	}
	return client
}

func moveMessageCount(t *testing.T, client *imapclient.Client, mailbox string) uint32 {
	data, err := client.Status(mailbox, &imap.StatusOptions{NumMessages: true}).Wait()
	if err != nil {
		t.Fatalf("Status(%q).Wait() = %v", mailbox, err)
	}
	if data.NumMessages == nil {
		t.Fatalf("Status(%q) missing MESSAGES", mailbox)
	}
	return *data.NumMessages
}

func TestMoveFallback(t *testing.T) {
	for _, tc := range []struct {
		name   string
		numSet imap.NumSet
	}{
		{"seq", imap.SeqSetNum(1)},
		{"uid", imap.UIDSetNum(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newMoveFallbackClient(t)

			if _, err := client.Move(tc.numSet, "Archive").Wait(); err != nil {
				t.Fatalf("Move().Wait() = %v", err)
			}
			if n := moveMessageCount(t, client, "INBOX"); n != 0 {
				t.Errorf("INBOX has %v messages, want 0", n)
			}
			if n := moveMessageCount(t, client, "Archive"); n != 1 {
				t.Errorf("Archive has %v messages, want 1", n)
			}
		})
	}
}

// Reported by @emmekappa in emersion/go-imap#809.
// If COPY fails, the messages must not be deleted from the source mailbox.
func TestMoveFallbackCopyError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		numSet imap.NumSet
	}{
		{"seq", imap.SeqSetNum(1)},
		{"uid", imap.UIDSetNum(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newMoveFallbackClient(t)

			if _, err := client.Move(tc.numSet, "Missing").Wait(); err == nil {
				t.Fatal("Move().Wait() = nil, want an error")
			}
			if n := moveMessageCount(t, client, "INBOX"); n != 1 {
				t.Errorf("INBOX has %v messages, want 1", n)
			}
		})
	}
}

// Do not expunge other messages marked for deletion when STORE fails.
// After a rejected command the next command on the wire should be NOOP.
func TestMoveFallbackStopsAfterError(t *testing.T) {
	for _, fail := range []string{"COPY", "STORE"} {
		t.Run(fail, func(t *testing.T) {
			c, done := newSelectIsolation307Peer(t, "IMAP4rev1 UIDPLUS", nil, func(br *bufio.Reader, conn net.Conn) error {
				var commands []string
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return err
					}
					fields := strings.Fields(line)
					tag, op := fields[0], fields[1]
					if op == "UID" {
						op = fields[2]
					}
					if op == "SEARCH" {
						if _, err := fmt.Fprintf(conn, "* SEARCH 1\r\n%s OK SEARCH result\r\n", tag); err != nil {
							return err
						}
						continue
					}
					status := "OK"
					if op == fail {
						status = "NO"
					}
					if _, err := fmt.Fprintf(conn, "%s %s %s result\r\n", tag, status, op); err != nil {
						return err
					}
					if op == "NOOP" {
						break
					}
					commands = append(commands, op)
				}
				want := "COPY"
				if fail == "STORE" {
					want = "COPY STORE"
				}
				if strings.Join(commands, " ") != want {
					return fmt.Errorf("got %v, want %s", commands, want)
				}
				return nil
			})
			_, err := c.Move(imap.SeqSetNum(1), "Archive").Wait()
			var status *imap.Error
			if !errors.As(err, &status) || status.Type != imap.StatusResponseTypeNo || status.Text != fail+" result" {
				t.Fatalf("Move returned %v, want %s failure", err, fail)
			}
			if err := c.Noop().Wait(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Adapted from Rod Boev's emersion/go-imap#829 (fbb3639). The fallback
// resolves UIDs first and must still finish STORE before UID EXPUNGE.
func TestMoveFallbackPreservesStoreClose(t *testing.T) {
	c, done := newSelectIsolation307Peer(t, "IMAP4rev1 UIDPLUS", nil, func(br *bufio.Reader, conn net.Conn) error {
		defer conn.Close()
		for _, step := range []struct{ command, reply string }{
			{"UID SEARCH UID 7", "* SEARCH 7\r\n%s OK SEARCH completed\r\n"},
			{`UID COPY 7 "Archive"`, "%s OK [COPYUID 42 7 9] copied\r\n"},
			{`UID STORE 7 +FLAGS.SILENT (\Deleted)`, "%s OK STORE completed\r\n"},
			{"UID EXPUNGE 7", "%s OK UID EXPUNGE completed\r\n"},
		} {
			line, err := br.ReadString('\n')
			if err != nil {
				return err
			}
			tag, command, ok := strings.Cut(strings.TrimSuffix(line, "\r\n"), " ")
			if !ok || command != step.command {
				return fmt.Errorf("got %q, want tagged %q", line, step.command)
			}
			if _, err := fmt.Fprintf(conn, step.reply, tag); err != nil {
				return err
			}
		}
		return nil
	})
	data, err := c.Move(imap.UIDSetNum(7), "Archive").Wait()
	if serverErr := <-done; serverErr != nil {
		t.Fatal(serverErr)
	}
	if err != nil {
		t.Fatalf("Move().Wait() = %v", err)
	}
	want := imap.UIDPairRange{Source: imap.UIDRange{Start: 7, Stop: 7}, Dest: imap.UIDRange{Start: 9, Stop: 9}}
	if data.UIDValidity != 42 || len(data.UIDMapping) != 1 || data.UIDMapping[0] != want {
		t.Errorf("MoveData = %#v, want UIDVALIDITY 42, source 7, destination 9", data)
	}
}
