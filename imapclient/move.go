package imapclient

import (
	"errors"
	"fmt"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/internal/imapwire"
)

var (
	errMoveReadOnly         = errors.New("imapclient: cannot move messages out of a read-only mailbox")
	errMoveSelectionChanged = errors.New("imapclient: another mailbox was selected while moving messages")
)

// Move sends a MOVE command.
//
// If the server doesn't support IMAP4rev2 nor the MOVE extension, a fallback
// with UID COPY + UID STORE + EXPUNGE commands is used. In this case, Move
// waits for each command before sending the next, stopping if one fails, and
// fails without copying anything if the selected mailbox is read-only.
//
// The fallback first looks up the UIDs of the messages with UID SEARCH. This
// makes all of its commands refer to the same messages, even if other clients
// add or remove some meanwhile.
//
// Unless the server supports UIDPLUS, the fallback removes all messages marked
// \Deleted in the selected mailbox, including unrelated ones.
func (c *Client) Move(numSet imap.NumSet, mailbox string) *MoveCommand {
	if !c.Caps().Has(imap.CapMove) {
		return c.moveFallback(numSet, mailbox)
	}

	cmd := &MoveCommand{}
	enc := c.beginCommand(uidCmdName("MOVE", imapwire.NumSetKind(numSet)), cmd)
	enc.SP().NumSet(numSet).SP().Mailbox(mailbox)
	enc.end()
	return cmd
}

// moveFallback implements Move with UID COPY, UID STORE +FLAGS.SILENT \Deleted
// and [UID] EXPUNGE.
//
// The commands can't be pipelined: the server would still delete the messages
// if COPY fails. They can't share numSet either: once COPY completes, sequence
// numbers and "*" can refer to other messages, and UIDs which didn't exist can
// have been assigned. These messages would be deleted without a copy.
func (c *Client) moveFallback(numSet imap.NumSet, mailbox string) *MoveCommand {
	cmd := &MoveCommand{}

	// Even a UID named individually may not be assigned to a message yet.
	var criteria imap.SearchCriteria
	switch numSet := numSet.(type) {
	case imap.SeqSet:
		criteria.SeqNum = []imap.SeqSet{numSet}
	case imap.UIDSet:
		criteria.UID = []imap.UIDSet{numSet}
	}
	search := c.UIDSearch(&criteria, nil)
	data, err := search.Wait()
	if err != nil {
		cmd.err = err
		return cmd
	}
	found, _ := data.All.(imap.UIDSet)
	uids := pinUIDs(numSet, found)
	if len(uids) == 0 {
		// Missing UIDs are ignored (RFC 9051 §6.4.9), but sequence numbers
		// must refer to existing messages.
		if _, ok := numSet.(imap.SeqSet); ok {
			cmd.err = fmt.Errorf("imapclient: no messages to move in sequence set %v", numSet)
		}
		return cmd
	}

	// UIDs are only meaningful in the mailbox they come from, so the commands
	// using them must not follow a SELECT. Client.mutex is held.
	sameSelection := func() error {
		if c.selectionSeq > search.seq {
			return errMoveSelectionChanged
		}
		return nil
	}
	// STORE would fail in a read-only mailbox and leave the copies behind. This
	// is checked last, because the server can change it at any time. SEARCH has
	// completed, and so has the SELECT before it: c.mailbox is up-to-date.
	canMove := func() error {
		if err := sameSelection(); err != nil {
			return err
		}
		if c.mailbox != nil && c.mailbox.ReadOnly {
			return errMoveReadOnly
		}
		return nil
	}

	enc := c.beginCommandIf("UID COPY", cmd, canMove)
	enc.SP().NumSet(uids).SP().Mailbox(mailbox)
	enc.end()
	if err := cmd.wait(); err != nil {
		return cmd // the error is returned by MoveCommand.Wait
	}

	store := c.store(uids, &imap.StoreFlags{
		Op:     imap.StoreFlagsAdd,
		Silent: true,
		Flags:  []imap.Flag{imap.FlagDeleted},
	}, nil, sameSelection)
	// Drain any FETCH responses and check STORE before expunging.
	cmd.storeErr = store.Close()
	if cmd.storeErr != nil {
		return cmd
	}

	if c.Caps().Has(imap.CapUIDPlus) {
		cmd.expunge = c.expunge(uids, sameSelection)
	} else {
		cmd.expunge = c.expunge(nil, sameSelection)
	}
	return cmd
}

// pinUIDs returns a set of UIDs which refers to the messages numSet matched,
// and never to any other. found has the UIDs of these messages.
//
// UIDs are assigned in ascending order (RFC 9051 §2.3.1.1), so a message added
// later is always above the highest UID found. Below it, ranges can be kept,
// rather than listing a possibly large number of UIDs.
func pinUIDs(numSet imap.NumSet, found imap.UIDSet) imap.UIDSet {
	if len(found) == 0 || found.Dynamic() {
		return nil
	}
	lowest, highest := found[0].Start, found[0].Stop
	for _, r := range found {
		lowest, highest = min(lowest, r.Start), max(highest, r.Stop)
	}

	var pinned imap.UIDSet
	switch numSet := numSet.(type) {
	case imap.SeqSet:
		if len(numSet) != 1 {
			return found
		}
		// Sequence numbers follow the order of UIDs, so a single range of
		// sequence numbers is a single range of UIDs.
		pinned.AddRange(lowest, highest)
	case imap.UIDSet:
		if imap.IsSearchRes(numSet) {
			return found
		}
		for _, r := range numSet {
			start, stop := r.Start, r.Stop
			if stop == 0 { // "*" or "n:*", both of which include the highest UID
				stop = highest
				if start == 0 || start > highest {
					start = highest
				}
			}
			if start <= highest {
				pinned.AddRange(start, min(stop, highest))
			}
		}
	}
	return pinned
}

// MoveCommand is a MOVE command.
type MoveCommand struct {
	commandBase
	data MoveData

	// Fallback
	storeErr error
	expunge  *ExpungeCommand
}

// Wait blocks until the MOVE command has completed.
//
// If the server doesn't support MOVE, the messages may have been copied to the
// destination without being removed from the selected mailbox. In this case,
// both the data of the copy and an error are returned, and moving the messages
// again would duplicate them. On any other error, the returned data is nil.
func (cmd *MoveCommand) Wait() (*MoveData, error) {
	if err := cmd.wait(); err != nil {
		return nil, err
	}
	err := cmd.storeErr
	if err == nil && cmd.expunge != nil {
		err = cmd.expunge.Close()
	}
	if err != nil {
		return &cmd.data, fmt.Errorf("imapclient: messages were copied, but removing them from the source mailbox failed: %w", err)
	}
	return &cmd.data, nil
}

// MoveData contains the data returned by a MOVE command.
type MoveData struct {
	// requires UIDPLUS or IMAP4rev2
	UIDValidity uint32
	// UIDMapping preserves the source/destination pairs in copying order.
	UIDMapping imap.UIDMapping
}
