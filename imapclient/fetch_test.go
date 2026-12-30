package imapclient_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapclient"
)

func TestFetch(t *testing.T) {
	client, server := newClientServerPair(t, imap.ConnStateSelected)
	defer client.Close()
	defer server.Close()

	seqSet := imap.SeqSetNum(1)
	bodySection := &imap.FetchItemBodySection{}
	fetchOptions := &imap.FetchOptions{
		BodySection: []*imap.FetchItemBodySection{bodySection},
	}
	messages, err := client.Fetch(seqSet, fetchOptions).Collect()
	if err != nil {
		t.Fatalf("failed to fetch first message: %v", err)
	} else if len(messages) != 1 {
		t.Fatalf("len(messages) = %v, want 1", len(messages))
	}

	msg := messages[0]
	if len(msg.BodySection) != 1 {
		t.Fatalf("len(msg.BodySection) = %v, want 1", len(msg.BodySection))
	}
	b := msg.FindBodySection(bodySection)
	if b == nil {
		t.Fatalf("FindBodySection() = nil")
	}
	body := strings.ReplaceAll(string(b), "\r\n", "\n")
	if body != simpleRawMessage {
		t.Errorf("body mismatch: got \n%v\n but want \n%v", body, simpleRawMessage)
	}
}

func TestFetchPartialOffsetEcho(t *testing.T) {
	client, server := newClientServerPair(t, imap.ConnStateSelected)
	defer client.Close()
	defer server.Close()

	const offset = int64(1)<<32 + 5

	bodySection := &imap.FetchItemBodySection{
		Partial: &imap.SectionPartial{Offset: offset, Size: 10},
	}
	messages, err := client.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{
		BodySection: []*imap.FetchItemBodySection{bodySection},
	}).Collect()
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(messages) != 1 || len(messages[0].BodySection) != 1 {
		t.Fatalf("got %v messages", len(messages))
	}

	got := messages[0].BodySection[0].Section.Partial
	if got == nil || got.Offset != offset {
		t.Errorf("echoed partial offset = %v, want %v", got, offset)
	}
	if messages[0].FindBodySection(bodySection) == nil {
		t.Errorf("FindBodySection() = nil, want the section the client asked for")
	}
}

// https://github.com/emersion/go-imap/issues/774
func TestFetch_emptyLiteralMissingSP(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()

	client := imapclient.New(clientConn, nil)
	defer client.Close()

	go func() {
		io.WriteString(serverConn, "* OK [CAPABILITY IMAP4rev1] ready\r\n")
		br := bufio.NewReader(serverConn)
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		tag, _, _ := strings.Cut(line, " ")
		io.WriteString(serverConn, "* 1 FETCH (BODY[HEADER.FIELDS (REFERENCES)] {0}\r\nUID 42)\r\n")
		io.WriteString(serverConn, tag+" OK FETCH completed\r\n")
	}()
	// FETCH responses belong to a selected mailbox (RFC 9051 section 11.3).
	client.SetStateForTest(imap.ConnStateSelected)

	bodySection := &imap.FetchItemBodySection{
		Specifier:    imap.PartSpecifierHeader,
		HeaderFields: []string{"References"},
		Peek:         true,
	}
	messages, err := client.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{
		UID:         true,
		BodySection: []*imap.FetchItemBodySection{bodySection},
	}).Collect()
	if err != nil {
		t.Fatalf("Fetch().Collect() = %v", err)
	} else if len(messages) != 1 {
		t.Fatalf("len(messages) = %v, want 1", len(messages))
	}
	if msg := messages[0]; msg.UID != 42 {
		t.Errorf("UID = %v, want 42", msg.UID)
	}
}

// RFC 9051 §6.4.5. Adapted from emersion/go-imap#820 by Omar Mohamad.
func TestFetchBinarySectionSetsSeen(t *testing.T) {
	for _, peek := range []bool{false, true} {
		t.Run(fmt.Sprintf("peek=%v", peek), func(t *testing.T) {
			client, server := newClientServerPair(t, imap.ConnStateSelected)
			defer client.Close()
			defer server.Close()

			seqSet := imap.SeqSetNum(1)
			before, err := client.Fetch(seqSet, &imap.FetchOptions{ModSeq: true}).Collect()
			if err != nil || len(before) != 1 {
				t.Fatalf("FETCH MODSEQ returned %d messages, err=%v", len(before), err)
			}
			fetchOptions := &imap.FetchOptions{
				BinarySection: []*imap.FetchItemBinarySection{{Peek: peek}},
			}
			if _, err := client.Fetch(seqSet, fetchOptions).Collect(); err != nil {
				t.Fatalf("Fetch() = %v", err)
			}

			messages, err := client.Fetch(seqSet, &imap.FetchOptions{Flags: true, ModSeq: true}).Collect()
			if err != nil {
				t.Fatalf("Fetch() = %v", err)
			} else if len(messages) != 1 {
				t.Fatalf("len(messages) = %v, want 1", len(messages))
			}

			if (messages[0].ModSeq > before[0].ModSeq) == peek {
				t.Errorf("MODSEQ went from %d to %d, want increase=%v", before[0].ModSeq, messages[0].ModSeq, !peek)
			}
			seen := false
			for _, flag := range messages[0].Flags {
				seen = seen || strings.EqualFold(string(flag), string(imap.FlagSeen))
			}
			if seen == peek {
				t.Errorf("\\Seen set = %v, want %v (flags: %v)", seen, !peek, messages[0].Flags)
			}
		})
	}
}
