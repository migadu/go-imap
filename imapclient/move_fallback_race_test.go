package imapclient_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapclient"
	"github.com/migadu/go-imap/imapserver"
)

// deliverDuringCopySession has a message delivered to INBOX right after each
// COPY, before the client learns that COPY has completed.
type deliverDuringCopySession struct {
	imapserver.Session
}

func (s deliverDuringCopySession) Copy(ctx context.Context, numSet imap.NumSet, dest string) (*imap.CopyData, error) {
	data, err := s.Session.Copy(ctx, numSet, dest)
	if err != nil {
		return nil, err
	}
	_, err = s.Session.Append(ctx, "INBOX", strings.NewReader(simpleRawMessage), &imap.AppendOptions{})
	return data, err
}

// A UID range can include UIDs which aren't assigned yet, and "*" moves. A
// message delivered after COPY must not be deleted, since it wasn't copied.
func TestMoveFallbackKeepsNewMessages(t *testing.T) {
	uidRange := func(start, stop imap.UID) (set imap.UIDSet) {
		set.AddRange(start, stop)
		return set
	}
	var seqStar imap.SeqSet
	seqStar.AddRange(1, 0)
	for _, set := range []imap.NumSet{uidRange(1, 100), uidRange(1, 0), uidRange(50, 0), imap.UIDSetNum(0), seqStar} {
		t.Run(fmt.Sprintf("%T/%v", set, set), func(t *testing.T) {
			c := newMoveFallbackClientWrapped(t, func(sess imapserver.Session) imapserver.Session {
				return deliverDuringCopySession{sess}
			})
			if _, err := c.Move(set, "Archive").Wait(); err != nil {
				t.Fatal(err)
			}
			if n := moveMessageCount(t, c, "Archive"); n != 1 {
				t.Errorf("Archive has %v messages, want 1", n)
			}
			data, err := c.UIDSearch(&imap.SearchCriteria{}, nil).Wait()
			if err != nil {
				t.Fatal(err)
			}
			if uids := data.All.String(); uids != "2" {
				t.Errorf("INBOX has UIDs %q, want only the new message 2", uids)
			}
		})
	}
}

// UIDs name other messages in another mailbox, so the fallback must stop once
// one is selected, whichever of its commands is running.
func TestMoveFallbackStopsWhenSelectionChanges(t *testing.T) {
	for _, during := range []string{"SEARCH", "COPY"} {
		t.Run(during, func(t *testing.T) {
			running := make(chan struct{})
			c, done := newSelectIsolation307Peer(t, "IMAP4rev1 UIDPLUS", nil, func(br *bufio.Reader, conn net.Conn) error {
				readCommand := func() (tag, name string, err error) {
					line, err := br.ReadString('\n')
					tag, name, _ = strings.Cut(strings.TrimSpace(line), " ")
					name, _, _ = strings.Cut(strings.TrimPrefix(name, "UID "), " ")
					return tag, name, err
				}
				changed := false
				for {
					tag, name, err := readCommand()
					if err != nil {
						return err
					}
					if changed && name != "NOOP" {
						return fmt.Errorf("got %s after another mailbox was selected, want NOOP", name)
					}

					var selectTag string
					if name == during {
						close(running)
						if selectTag, _, err = readCommand(); err != nil {
							return err
						}
						changed = true
					}
					switch name {
					case "SELECT":
						err = writeSelectIsolation307Data(conn, tag, 1, `\Seen`, `\Seen`)
					case "SEARCH":
						_, err = fmt.Fprintf(conn, "* SEARCH 1\r\n%s OK done\r\n", tag)
					case "COPY":
						_, err = fmt.Fprintf(conn, "%s OK [COPYUID 7 1 31] copied\r\n", tag)
					default:
						_, err = fmt.Fprintf(conn, "%s OK done\r\n", tag)
					}
					if err == nil && selectTag != "" {
						err = writeSelectIsolation307Data(conn, selectTag, 1, `\Seen`, `\Seen`)
					}
					if err != nil || name == "NOOP" {
						return err
					}
				}
			})
			if _, err := c.Select("Work", nil).Wait(); err != nil {
				t.Fatal(err)
			}

			type result struct {
				data *imapclient.MoveData
				err  error
			}
			moved := make(chan result, 1)
			go func() {
				data, err := c.Move(imap.SeqSetNum(1), "Archive").Wait()
				moved <- result{data, err}
			}()
			<-running
			if _, err := c.Select("Other", nil).Wait(); err != nil {
				t.Fatal(err)
			}
			res := <-moved
			if err := c.Noop().Wait(); err != nil {
				t.Error(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if res.err == nil {
				t.Error("Move succeeded without removing the message")
			}
			if copied := res.data != nil && res.data.UIDValidity == 7; copied != (during == "COPY") {
				t.Errorf("MoveData = %+v, want the result of COPY only if it was sent", res.data)
			}
		})
	}
}

// Retrying a move whose COPY succeeded duplicates the messages, so the caller
// must be able to tell this failure from one which left nothing behind.
func TestMoveFallbackReportsPartialCompletion(t *testing.T) {
	for _, fail := range []string{"COPY", "STORE", "EXPUNGE"} {
		t.Run(fail, func(t *testing.T) {
			c, done := newSelectIsolation307Peer(t, "IMAP4rev1 UIDPLUS", nil, func(br *bufio.Reader, conn net.Conn) error {
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return err
					}
					tag, command, _ := strings.Cut(line, " ")
					command, _, _ = strings.Cut(strings.TrimPrefix(command, "UID "), " ")
					if command == "SEARCH" {
						if _, err := io.WriteString(conn, "* SEARCH 1\r\n"); err != nil {
							return err
						}
					}
					status := "OK"
					if command == fail {
						status = "NO"
					} else if command == "COPY" {
						status = "OK [COPYUID 7 1 31]"
					}
					if _, err := fmt.Fprintf(conn, "%s %s %s result\r\n", tag, status, command); err != nil {
						return err
					}
					if command == fail {
						return nil
					}
				}
			})
			data, err := c.Move(imap.UIDSetNum(1), "Archive").Wait()
			var status *imap.Error
			if !errors.As(err, &status) || status.Text != fail+" result" {
				t.Fatalf("Move returned %v, want %s failure", err, fail)
			}
			if copied := data != nil && data.UIDValidity == 7; copied != (fail != "COPY") {
				t.Errorf("after %s failed, MoveData = %+v", fail, data)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Move must look at the mailbox being selected, not at the previous one, when
// it is pipelined with SELECT or EXAMINE.
func TestMoveFallbackPipelinedWithSelect(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("readOnly=%v", readOnly), func(t *testing.T) {
			c := newMoveFallbackClient(t)
			if _, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: !readOnly}).Wait(); err != nil {
				t.Fatal(err)
			}
			sel := c.Select("INBOX", &imap.SelectOptions{ReadOnly: readOnly})
			_, err := c.Move(imap.UIDSetNum(1), "Archive").Wait()
			if (err != nil) != readOnly {
				t.Errorf("Move() = %v", err)
			}
			if _, err := sel.Wait(); err != nil {
				t.Fatal(err)
			}
			want := uint32(1)
			if readOnly {
				want = 0
			}
			if n := moveMessageCount(t, c, "Archive"); n != want {
				t.Errorf("Archive has %v messages, want %v", n, want)
			}
		})
	}
}
