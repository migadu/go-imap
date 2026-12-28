package imapclient_test

import (
	"slices"
	"testing"
	"time"

	"github.com/migadu/go-imap"
)

// RFC 9051 §6.3.6. Adapted from emersion/go-imap#821 by Omar Mohamad.
func TestRenameInbox(t *testing.T) {
	client, server := newClientServerPair(t, imap.ConnStateSelected)
	defer client.Close()
	defer server.Close()

	if _, ok := server.(*dovecotServer); ok {
		t.Skip("Dovecot refuses to rename INBOX in this setup")
	}

	// With more than one message, every EXPUNGE must use the updated
	// sequence numbers. The selected mailbox remains INBOX throughout.
	date := time.Date(2021, time.April, 25, 13, 26, 0, 0, time.UTC)
	appendCmd := client.Append("INBOX", int64(len(simpleRawMessage)), &imap.AppendOptions{
		Flags: []imap.Flag{imap.FlagFlagged},
		Time:  date,
	})
	if _, err := appendCmd.Write([]byte(simpleRawMessage)); err != nil {
		t.Fatal(err)
	}
	if err := appendCmd.Close(); err != nil {
		t.Fatal(err)
	}
	last, err := appendCmd.Wait()
	if err != nil {
		t.Fatal(err)
	}

	if err := client.Rename("INBOX", "Old", nil).Wait(); err != nil {
		t.Fatalf("Rename() = %v", err)
	}

	if selected := client.Mailbox(); selected == nil || selected.Name != "INBOX" || selected.NumMessages != 0 {
		t.Errorf("selected mailbox after rename = %+v, want an empty INBOX", selected)
	}

	for mailbox, want := range map[string]uint32{"INBOX": 0, "Old": 2} {
		data, err := client.Status(mailbox, &imap.StatusOptions{NumMessages: true, UIDValidity: true, UIDNext: true}).Wait()
		if err != nil {
			t.Fatalf("Status(%q) = %v", mailbox, err)
		} else if data.NumMessages == nil || *data.NumMessages != want {
			t.Errorf("Status(%q).NumMessages = %v, want %v", mailbox, data.NumMessages, want)
		}
		if mailbox == "INBOX" && (data.UIDValidity != last.UIDValidity || data.UIDNext != last.UID+1) {
			t.Errorf("INBOX UID state changed after rename: %+v, last APPEND %+v", data, last)
		}
		if mailbox == "Old" && data.UIDValidity == last.UIDValidity {
			t.Error("new mailbox did not get a fresh UIDVALIDITY")
		}
	}

	if _, err := client.Select("Old", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	messages, err := client.Fetch(imap.SeqSetNum(2), &imap.FetchOptions{Flags: true, InternalDate: true}).Collect()
	if err != nil || len(messages) != 1 {
		t.Fatalf("fetching the second message returned %d messages, err=%v", len(messages), err)
	}
	if !messages[0].InternalDate.Equal(date) || !slices.Contains(messages[0].Flags, imap.FlagFlagged) {
		t.Errorf("copied message has date %v and flags %v", messages[0].InternalDate, messages[0].Flags)
	}
}
