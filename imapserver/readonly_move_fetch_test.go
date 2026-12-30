package imapserver

import (
	"context"
	"errors"
	"testing"

	"github.com/migadu/go-imap"
)

type readOnlyMoveSession struct {
	unselectRecordingSession
	moved bool
}

func (s *readOnlyMoveSession) Move(ctx context.Context, w *MoveWriter, numSet imap.NumSet, dest string) error {
	s.moved = true
	return nil
}

// Even on a READ-ONLY SELECT with private flags enabled, MOVE would delete
// shared messages. See emersion/go-imap#797 and #799.
func TestReadOnlyRejectsMove(t *testing.T) {
	for _, kind := range []NumKind{NumKindSeq, NumKindUID} {
		for _, tc := range []struct {
			name              string
			examine, readOnly bool
		}{
			{"EXAMINE", true, false},
			{"READ-ONLY SELECT", false, true},
			{"READ-WRITE SELECT", false, false},
		} {
			t.Run(tc.name+"/"+kind.String(), func(t *testing.T) {
				sess := &readOnlyMoveSession{}
				sess.selectData = &imap.SelectData{ReadOnly: tc.readOnly, PermanentFlags: []imap.Flag{imap.FlagSeen}}
				c := newUnselectTestConn(t, sess)
				if err := c.handleSelect("T1", argsDecoder(" INBOX"), tc.examine); err != nil {
					t.Fatal(err)
				}
				err := c.handleMove(argsDecoder(" 1 Archive"), kind)
				if tc.readOnly || tc.examine {
					var imapErr *imap.Error
					if !errors.As(err, &imapErr) || imapErr.Type != imap.StatusResponseTypeNo || sess.moved {
						t.Errorf("MOVE returned %v, backend called=%v, want NO without backend call", err, sess.moved)
					}
				} else if err != nil || !sess.moved {
					t.Errorf("MOVE returned %v, backend called=%v, want success", err, sess.moved)
				}
			})
		}
	}
}

type readOnlyFetchSession struct {
	unselectRecordingSession
	options *imap.FetchOptions
}

func (s *readOnlyFetchSession) Fetch(ctx context.Context, w *FetchWriter, numSet imap.NumSet, options *imap.FetchOptions) error {
	s.options = options
	return nil
}

// Test the options reaching the backend even when it does not itself
// implement implicit flag updates for every section type.
func TestReadOnlyFetchDoesNotSetSeen(t *testing.T) {
	for _, tc := range []struct {
		name              string
		examine, readOnly bool
		private           bool
		forcePeek         bool
	}{
		{"EXAMINE", true, false, false, true},
		{"READ-ONLY SELECT", false, true, false, true},
		{"READ-WRITE SELECT", false, false, false, false},
		// A user with "s" but not "w" keeps a private \Seen, which FETCH
		// BODY[...] sets (RFC 4314 §4). EXAMINE never changes it.
		{"READ-ONLY SELECT with private flags", false, true, true, false},
		{"EXAMINE with private flags", true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := &readOnlyFetchSession{}
			sess.selectData = &imap.SelectData{ReadOnly: tc.readOnly}
			if tc.private {
				sess.selectData.PermanentFlags = []imap.Flag{imap.FlagSeen}
			}
			c := newUnselectTestConn(t, sess)
			if err := c.handleSelect("T1", argsDecoder(" INBOX"), tc.examine); err != nil {
				t.Fatal(err)
			}
			dec := argsDecoder(" 1 (BODY[] BODY[TEXT] RFC822 RFC822.TEXT BINARY[1] BODY.PEEK[2] BINARY.PEEK[2])")
			if err := c.handleFetch(dec, NumKindSeq); err != nil {
				t.Fatal(err)
			}
			opt := sess.options
			if opt == nil || len(opt.BodySection) != 5 || len(opt.BinarySection) != 2 {
				t.Fatalf("unexpected FETCH options: %+v", opt)
			}
			for i, bs := range opt.BodySection {
				if want := tc.forcePeek || i == 4; bs.Peek != want {
					t.Errorf("BODY section %d: Peek=%v, want %v", i, bs.Peek, want)
				}
			}
			for i, bs := range opt.BinarySection {
				if want := tc.forcePeek || i == 1; bs.Peek != want {
					t.Errorf("BINARY section %d: Peek=%v, want %v", i, bs.Peek, want)
				}
			}
		})
	}
}
