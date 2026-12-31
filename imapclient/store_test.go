package imapclient_test

import (
	"reflect"
	"testing"

	"github.com/migadu/go-imap"
)

func TestStore(t *testing.T) {
	client, server := newClientServerPair(t, imap.ConnStateSelected)
	defer client.Close()
	defer server.Close()

	seqSet := imap.SeqSetNum(1)
	storeFlags := imap.StoreFlags{
		Op:    imap.StoreFlagsAdd,
		Flags: []imap.Flag{imap.FlagDeleted},
	}
	storeCmd := client.Store(seqSet, &storeFlags, nil)
	msgs, err := storeCmd.Collect()
	if err != nil {
		t.Fatalf("Store().Collect() = %v", err)
	} else if len(msgs) != 1 {
		t.Fatalf("len(msgs) = %v, want %v", len(msgs), 1)
	}
	msg := msgs[0]
	if msg.SeqNum != 1 {
		t.Errorf("msg.SeqNum = %v, want %v", msg.SeqNum, 1)
	}

	found := false
	for _, f := range msg.Flags {
		if f == imap.FlagDeleted {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("msg.Flags is missing deleted flag: %v", msg.Flags)
	}
	if modified := storeCmd.Modified(); modified != nil {
		t.Errorf("Modified() = %v without MODIFIED response, want nil", modified)
	}
}

// Adapted from Rod Boev's emersion/go-imap#829 (fbb3639). The fork returns
// the set in the STORE command's number space, including sequence numbers.
func TestStoreModifiedUIDs(t *testing.T) {
	for _, test := range []struct {
		name     string
		numSet   imap.NumSet
		response string
		command  string
	}{
		{"UID singleton", imap.UIDSetNum(7), "7", "UID STORE 7"},
		{"UID range", imap.UIDSetNum(7, 8, 9, 11), "7:9,11", "UID STORE 7:9,11"},
		{"sequence number", imap.SeqSetNum(7), "7", "STORE 7"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newModifiedPeer(t, test.command+` (UNCHANGEDSINCE 100) +FLAGS (\Deleted)`, "OK [MODIFIED "+test.response+"] completed")
			cmd := c.Store(test.numSet, &imap.StoreFlags{
				Op:    imap.StoreFlagsAdd,
				Flags: []imap.Flag{imap.FlagDeleted},
			}, &imap.StoreOptions{UnchangedSince: 100})
			if err := cmd.Close(); err != nil {
				t.Fatalf("Store().Close() = %v", err)
			}
			modified := cmd.Modified()
			if !reflect.DeepEqual(modified, test.numSet) {
				t.Fatalf("Modified() = %T %v, want %T %v", modified, modified, test.numSet, test.numSet)
			}
			switch set := modified.(type) {
			case imap.UIDSet:
				set[0].Start = 99
			case imap.SeqSet:
				set[0].Start = 99
			}
			if got := cmd.Modified().String(); got != test.response {
				t.Errorf("Modified() after caller mutation = %q, want %q", got, test.response)
			}
		})
	}
}

func TestStoreModifiedUIDsRejectsTaggedNOAndBAD(t *testing.T) {
	for _, typ := range []string{"NO", "BAD"} {
		t.Run(typ, func(t *testing.T) {
			c := newModifiedPeer(t, `UID STORE 7 (UNCHANGEDSINCE 100) +FLAGS (\Deleted)`, typ+" rejected")
			cmd := c.Store(imap.UIDSetNum(7), &imap.StoreFlags{
				Op:    imap.StoreFlagsAdd,
				Flags: []imap.Flag{imap.FlagDeleted},
			}, &imap.StoreOptions{UnchangedSince: 100})
			if err := cmd.Close(); err == nil {
				t.Fatalf("Store().Close() = nil, want tagged %s error", typ)
			} else if imapErr, ok := err.(*imap.Error); !ok || string(imapErr.Type) != typ {
				t.Fatalf("Store().Close() = %T %v, want *imap.Error %s", err, err, typ)
			}
			if modified := cmd.Modified(); modified != nil {
				t.Errorf("Modified() = %v after tagged %s without MODIFIED, want nil", modified, typ)
			}
		})
	}
}
