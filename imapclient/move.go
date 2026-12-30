package imapclient

import (
	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/internal/imapwire"
)

// Move sends a MOVE command.
//
// If the server doesn't support IMAP4rev2 nor the MOVE extension, a fallback
// with COPY + STORE + EXPUNGE commands is used. In this case, Move waits for
// COPY and STORE in turn, stopping if either fails. Unless numSet is a UIDSet
// and the server supports UIDPLUS, EXPUNGE removes all messages marked
// \Deleted in the selected mailbox, including unrelated ones.
func (c *Client) Move(numSet imap.NumSet, mailbox string) *MoveCommand {
	// If the server doesn't support MOVE, fallback to [UID] COPY,
	// [UID] STORE +FLAGS.SILENT \Deleted and [UID] EXPUNGE
	cmdName := "MOVE"
	if !c.Caps().Has(imap.CapMove) {
		cmdName = "COPY"
	}

	cmd := &MoveCommand{}
	enc := c.beginCommand(uidCmdName(cmdName, imapwire.NumSetKind(numSet)), cmd)
	enc.SP().NumSet(numSet).SP().Mailbox(mailbox)
	enc.end()

	if cmdName == "COPY" {
		// Don't pipeline STORE and EXPUNGE: the server would still delete the
		// messages if COPY fails
		if err := cmd.wait(); err != nil {
			return cmd // the error is returned by MoveCommand.Wait
		}

		store := c.Store(numSet, &imap.StoreFlags{
			Op:     imap.StoreFlagsAdd,
			Silent: true,
			Flags:  []imap.Flag{imap.FlagDeleted},
		}, nil)
		// Drain any FETCH responses and check STORE before expunging.
		cmd.storeErr = store.Close()
		if cmd.storeErr != nil {
			return cmd
		}
		if uidSet, ok := numSet.(imap.UIDSet); ok && c.Caps().Has(imap.CapUIDPlus) {
			cmd.expunge = c.UIDExpunge(uidSet)
		} else {
			cmd.expunge = c.Expunge()
		}
	}

	return cmd
}

// MoveCommand is a MOVE command.
type MoveCommand struct {
	commandBase
	data MoveData

	// Fallback
	storeErr error
	expunge  *ExpungeCommand
}

func (cmd *MoveCommand) Wait() (*MoveData, error) {
	if err := cmd.wait(); err != nil {
		return nil, err
	}
	if cmd.storeErr != nil {
		return nil, cmd.storeErr
	}
	if cmd.expunge != nil {
		if err := cmd.expunge.Close(); err != nil {
			return nil, err
		}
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
