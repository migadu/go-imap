package imapclient

import (
	"testing"

	"github.com/migadu/go-imap"
)

func TestPinUIDs(t *testing.T) {
	seqs := func(ranges ...imap.SeqRange) imap.SeqSet { return ranges }
	uids := func(ranges ...imap.UIDRange) imap.UIDSet { return ranges }
	found := uids(imap.UIDRange{Start: 3, Stop: 4}, imap.UIDRange{Start: 9, Stop: 9})
	for _, tc := range []struct {
		name  string
		set   imap.NumSet
		found imap.UIDSet
		want  string
	}{
		{"seq range", seqs(imap.SeqRange{Start: 1, Stop: 3}), found, "3:9"},
		{"seq open range", seqs(imap.SeqRange{Start: 1}), found, "3:9"},
		{"seq star", seqs(imap.SeqRange{}), imap.UIDSetNum(9), "9"},
		// Messages between the ranges aren't part of the set, so the UIDs
		// can't be merged into one range.
		{"seq ranges", seqs(imap.SeqRange{Start: 1, Stop: 2}, imap.SeqRange{Start: 5, Stop: 5}), found, "3:4,9"},
		{"uid range", uids(imap.UIDRange{Start: 2, Stop: 100}), found, "2:9"},
		{"uid range within", uids(imap.UIDRange{Start: 2, Stop: 5}), imap.UIDSetNum(3, 4), "2:4"},
		{"uid open range", uids(imap.UIDRange{Start: 4}), imap.UIDSetNum(4, 9), "4:9"},
		{"uid open range above", uids(imap.UIDRange{Start: 50}), imap.UIDSetNum(9), "9"},
		{"uid star", uids(imap.UIDRange{}), imap.UIDSetNum(9), "9"},
		{"uid single and range above", uids(imap.UIDRange{Start: 3, Stop: 3}, imap.UIDRange{Start: 20, Stop: 30}), imap.UIDSetNum(3), "3"},
		{"search result", imap.SearchRes(), found, "3:4,9"},
		{"nothing found", uids(imap.UIDRange{Start: 20, Stop: 30}), nil, ""},
		{"invalid search result", uids(imap.UIDRange{Start: 1}), uids(imap.UIDRange{Start: 1}), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := pinUIDs(tc.set, tc.found).String(); got != tc.want {
				t.Errorf("pinUIDs(%v, %v) = %q, want %q", tc.set, tc.found, got, tc.want)
			}
		})
	}
}
