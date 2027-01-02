package imapclient_test

import (
	"bufio"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapclient"
)

// A successful command must deliver the matching response, including the
// updated flags of a non-silent STORE. The out-of-range UID case is based on
// René Neumann (@Necoro)'s TestClient_Fetch_Uid_Dynamic in emersion/go-imap#431.
func TestFetchStoreStar(t *testing.T) {
	var above imap.UIDSet
	above.AddRange(4, 0)
	for _, tc := range []struct {
		name string
		set  imap.NumSet
	}{
		{"sequence", imap.SeqSetNum(0)},
		{"UID", imap.UIDSetNum(0)},
		{"UID above maximum", above},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, server := newClientServerPair(t, imap.ConnStateSelected)
			defer server.Close()
			defer c.Close()
			msgs, err := c.Fetch(tc.set, &imap.FetchOptions{UID: true, Envelope: true}).Collect()
			if err != nil {
				t.Fatal(err)
			}
			if len(msgs) != 1 || msgs[0].SeqNum != 1 || msgs[0].UID != 1 || msgs[0].Envelope == nil {
				t.Errorf("FETCH %v returned %v, want the envelope of UID 1", tc.set, msgs)
			}
			msgs, err = c.Store(tc.set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagFlagged}}, nil).Collect()
			if err != nil {
				t.Fatal(err)
			}
			if len(msgs) != 1 || msgs[0].SeqNum != 1 || !slices.Contains(msgs[0].Flags, imap.FlagFlagged) {
				t.Errorf("STORE %v returned %v, want message 1 with \\Flagged", tc.set, msgs)
			}
			msgs, err = c.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{Flags: true}).Collect()
			if err != nil || len(msgs) != 1 || !slices.Contains(msgs[0].Flags, imap.FlagFlagged) {
				t.Errorf("checking stored flags: %v, %v", msgs, err)
			}
		})
	}
}

// The last sequence number identifies the highest UID even with holes.
// Honor the latest count before the response, including a preceding EXPUNGE,
// but a new arrival cannot be a second answer to the same wildcard.
func TestUIDFetchStarRouting(t *testing.T) {
	for _, set := range []imap.UIDSet{imap.UIDSetNum(0), {{Start: 99, Stop: 0}}} {
		t.Run(set.String(), func(t *testing.T) {
			updates := make(chan imap.UID, 8)
			c := newUIDFetchWireClient(t, &imapclient.Options{UnilateralDataHandler: &imapclient.UnilateralDataHandler{
				Fetch: func(m *imapclient.FetchMessageData) {
					msg, err := m.Collect()
					if err != nil {
						t.Error(err)
						return
					}
					updates <- msg.UID
				},
			}}, func(conn net.Conn, br *bufio.Reader) error {
				tag, err := readUIDFetchWireCommand(br)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(conn, "* 3 EXISTS\r\n* 3 EXPUNGE\r\n"+
					"* 1 FETCH (UID 7 FLAGS (\\Answered))\r\n"+
					"* 2 FETCH (FLAGS (\\Seen))\r\n"+
					"* 2 FETCH (BODY[] {4}\r\ndata UID 42)\r\n"+
					"* 2 FETCH (UID 42 FLAGS (\\Seen))\r\n"+
					"* 3 EXISTS\r\n* 3 FETCH (UID 120 FLAGS ())\r\n%s OK done\r\n", tag)
				return err
			})
			section := &imap.FetchItemBodySection{Peek: true}
			msgs, err := c.Fetch(set, &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{section}}).Collect()
			if err != nil {
				t.Fatal(err)
			}
			if len(msgs) != 1 || msgs[0].UID != 42 || msgs[0].SeqNum != 2 || string(msgs[0].FindBodySection(section)) != "data" {
				t.Fatalf("UID FETCH %v returned %v, want only UID 42 with body data", set, msgs)
			}
			var got []imap.UID
			for range 4 {
				select {
				case uid := <-updates:
					got = append(got, uid)
				case <-time.After(2 * time.Second):
					t.Fatalf("missing unilateral FETCH, got UIDs %v", got)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, []imap.UID{0, 7, 42, 120}) {
				t.Errorf("unilateral UIDs = %v", got)
			}
		})
	}
}

func TestFetchStarMixedSet(t *testing.T) {
	for _, set := range []imap.NumSet{imap.SeqSetNum(1, 0), imap.UIDSetNum(5, 0)} {
		t.Run(set.String(), func(t *testing.T) {
			c := newUIDFetchWireClient(t, nil, func(conn net.Conn, br *bufio.Reader) error {
				tag, err := readSelectIsolation307Command(br)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(conn, "* 3 EXISTS\r\n* 2 FETCH (UID 7 FLAGS ())\r\n* 3 FETCH (UID 42)\r\n* 1 FETCH (UID 5)\r\n%s OK done\r\n", tag)
				return err
			})
			msgs, err := c.Fetch(set, &imap.FetchOptions{UID: true}).Collect()
			if err != nil || len(msgs) != 2 || msgs[0].UID != 42 || msgs[1].UID != 5 {
				t.Fatalf("FETCH %v returned %v, %v, want UIDs 42 and 5", set, msgs, err)
			}
		})
	}
}

// The same match must apply before reading literals. A sequence FETCH
// preceding a UID command can stream its body without the UID buffer limit.
func TestFetchStarStreamsBeforeUIDStore(t *testing.T) {
	body := strings.Repeat("x", 100)
	c := newUIDBufferLimitClient(t, &imapclient.Options{MaxFetchBufferSize: 16}, func(conn net.Conn, br *bufio.Reader) error {
		fetch, err := readSelectIsolation307Command(br)
		if err != nil {
			return err
		}
		store, err := readSelectIsolation307Command(br)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(conn, "* 2 EXISTS\r\n* 2 FETCH (BODY[] {%d}\r\n%s)\r\n%s OK fetched\r\n* 2 FETCH (UID 42 FLAGS (\\Seen))\r\n%s OK stored\r\n", len(body), body, fetch, store)
		return err
	})
	section := &imap.FetchItemBodySection{}
	fetch := c.Fetch(imap.SeqSetNum(0), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{section}})
	store := c.Store(imap.UIDSetNum(42), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagSeen}}, nil)
	msgs, err := fetch.Collect()
	if err != nil || len(msgs) != 1 || string(msgs[0].FindBodySection(section)) != body {
		t.Fatalf("FETCH * = %v, %v, want streamed body", msgs, err)
	}
	msgs, err = store.Collect()
	if err != nil || len(msgs) != 1 || msgs[0].UID != 42 {
		t.Fatalf("UID STORE = %v, %v, want UID 42", msgs, err)
	}
}
