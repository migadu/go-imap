package imapclient_test

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
)

// deliverOnceSession has a single message delivered to INBOX while the given
// command runs, before the client learns that the command has completed.
type deliverOnceSession struct {
	imapserver.Session
	during    string
	delivered *atomic.Bool
}

func (s deliverOnceSession) deliver(ctx context.Context, command string) error {
	if command != s.during || s.delivered.Swap(true) {
		return nil
	}
	_, err := s.Session.Append(ctx, "INBOX", strings.NewReader(simpleRawMessage), &imap.AppendOptions{})
	return err
}

func (s deliverOnceSession) Search(ctx context.Context, kind imapserver.NumKind, criteria *imap.SearchCriteria, options *imap.SearchOptions) (*imap.SearchData, error) {
	data, err := s.Session.Search(ctx, kind, criteria, options)
	if err == nil {
		err = s.deliver(ctx, "SEARCH")
	}
	return data, err
}

func (s deliverOnceSession) Copy(ctx context.Context, numSet imap.NumSet, dest string) (*imap.CopyData, error) {
	data, err := s.Session.Copy(ctx, numSet, dest)
	if err == nil {
		err = s.deliver(ctx, "COPY")
	}
	return data, err
}

// Naming a UID individually doesn't mean that it exists: it can be assigned to
// a message delivered during the move, which must then survive.
func TestMoveFallbackKeepsUnassignedUIDs(t *testing.T) {
	for _, tc := range []struct {
		set    imap.UIDSet
		copied uint32
	}{
		{imap.UIDSetNum(3), 0},
		{imap.UIDSetNum(1, 3), 1},
		{imap.UIDSetNum(2, 3), 1},
	} {
		for _, during := range []string{"SEARCH", "COPY"} {
			t.Run(fmt.Sprintf("%v/%v", tc.set, during), func(t *testing.T) {
				var delivered atomic.Bool
				c := newMoveFallbackClientWrapped(t, func(sess imapserver.Session) imapserver.Session {
					return deliverOnceSession{sess, during, &delivered}
				})
				appendCmd := c.Append("INBOX", int64(len(simpleRawMessage)), nil)
				if _, err := appendCmd.Write([]byte(simpleRawMessage)); err != nil {
					t.Fatal(err)
				}
				if err := appendCmd.Close(); err != nil {
					t.Fatal(err)
				}
				if _, err := appendCmd.Wait(); err != nil {
					t.Fatal(err)
				}

				if _, err := c.Move(tc.set, "Archive").Wait(); err != nil {
					t.Fatal(err)
				}
				var want imap.UIDSet
				for _, uid := range []imap.UID{1, 2} {
					if !tc.set.Contains(uid) {
						want.AddNum(uid)
					}
				}
				// Without any message to copy, no COPY has to be sent.
				if delivered.Load() {
					want.AddNum(3)
				}
				data, err := c.UIDSearch(&imap.SearchCriteria{}, nil).Wait()
				if err != nil {
					t.Fatal(err)
				}
				if got := data.All.String(); got != want.String() {
					t.Errorf("INBOX has UIDs %q, want %q", got, want)
				}
				if n := moveMessageCount(t, c, "Archive"); n != tc.copied {
					t.Errorf("Archive has %v messages, want %v", n, tc.copied)
				}
			})
		}
	}
}

// The server can revoke write access at any time. When it does while the
// fallback looks up the messages, COPY must not follow, since STORE would be
// refused and leave the copies behind.
func TestMoveFallbackReadOnlyDuringSearch(t *testing.T) {
	for _, set := range []imap.NumSet{imap.SeqSetNum(1), imap.UIDSetNum(1), imap.UIDSetNum(1, 2)} {
		for _, tagged := range []bool{false, true} {
			t.Run(fmt.Sprintf("%T/%v/tagged=%v", set, set, tagged), func(t *testing.T) {
				var copies atomic.Int32
				c, done := newSelectIsolation307Peer(t, "IMAP4rev1 UIDPLUS", nil, func(br *bufio.Reader, conn net.Conn) error {
					tag, err := readSelectIsolation307Command(br)
					if err != nil {
						return err
					}
					if err := writeSelectIsolation307Data(conn, tag, 2, `\Seen`, `\Seen`); err != nil {
						return err
					}
					for {
						line, err := br.ReadString('\n')
						if err != nil {
							return err
						}
						tag, command, _ := strings.Cut(strings.TrimSpace(line), " ")
						resp := tag + " OK done\r\n"
						switch {
						case strings.HasPrefix(command, "UID SEARCH ") && tagged:
							resp = "* SEARCH 1\r\n" + tag + " OK [READ-ONLY] access changed\r\n"
						case strings.HasPrefix(command, "UID SEARCH "):
							resp = "* OK [READ-ONLY] access changed\r\n* SEARCH 1\r\n" + resp
						case strings.HasPrefix(command, "UID COPY "):
							copies.Add(1)
						case strings.HasPrefix(command, "UID STORE "):
							resp = tag + " NO Mailbox is read-only\r\n"
						}
						if _, err := fmt.Fprint(conn, resp); err != nil {
							return err
						}
						if command == "NOOP" {
							return nil
						}
					}
				})
				if _, err := c.Select("INBOX", nil).Wait(); err != nil {
					t.Fatal(err)
				}
				if data, err := c.Move(set, "Archive").Wait(); err == nil || data != nil {
					t.Errorf("Move() = %+v, %v, want only an error", data, err)
				}
				if err := c.Noop().Wait(); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if n := copies.Load(); n != 0 {
					t.Errorf("sent %v COPY commands from a read-only mailbox", n)
				}
			})
		}
	}
}
