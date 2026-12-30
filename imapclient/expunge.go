package imapclient

import (
	"github.com/migadu/go-imap"
)

// Expunge sends an EXPUNGE command.
func (c *Client) Expunge() *ExpungeCommand {
	return c.expunge(nil, nil)
}

// UIDExpunge sends a UID EXPUNGE command.
//
// This command requires support for IMAP4rev2 or the UIDPLUS extension.
func (c *Client) UIDExpunge(uids imap.UIDSet) *ExpungeCommand {
	if uids == nil {
		// An empty set is an error, not a request to expunge everything.
		uids = imap.UIDSet{}
	}
	return c.expunge(uids, nil)
}

// expunge sends UID EXPUNGE, or EXPUNGE if uids is nil. See beginCommandIf for
// check.
func (c *Client) expunge(uids imap.UIDSet, check func() error) *ExpungeCommand {
	cmd := &ExpungeCommand{seqNums: make(chan uint32, 128)}
	name := "EXPUNGE"
	if uids != nil {
		name = "UID EXPUNGE"
	}
	enc := c.beginCommandIf(name, cmd, check)
	if uids != nil {
		enc.SP().NumSet(uids)
	}
	enc.end()
	return cmd
}

func (c *Client) handleExpunge(seqNum uint32) error {
	// Dropped with no mailbox selected, even when a pending EXPUNGE asked for
	// it: there is no message it can be about.
	if c.ignoresMailboxData() {
		return nil
	}

	activeSelect := c.activeSelectCmd()
	if activeSelect != nil && activeSelect.data.NumMessages > 0 {
		activeSelect.data.NumMessages--
	}
	// An EXPUNGE command sent after SELECT cannot own an update from before
	// that selection's boundary. Stop at SELECT instead of skipping over it.
	pending := c.findPendingCmdFunc(func(cmd command) bool {
		if isSelectionBarrier(cmd) {
			return true
		}
		_, ok := cmd.(*ExpungeCommand)
		return ok
	})
	cmd, _ := pending.(*ExpungeCommand)
	apply := func() error {
		c.mutex.Lock()
		if c.state == imap.ConnStateSelected && c.mailbox.NumMessages > 0 {
			c.mailbox = c.mailbox.copy()
			c.mailbox.NumMessages--
		}
		c.mutex.Unlock()
		if cmd == nil {
			if handler := c.options.unilateralDataHandler().Expunge; handler != nil {
				return c.runUnilateralHandler(func() { handler(seqNum) })
			}
		}
		return nil
	}
	if cmd == nil {
		return c.deferSelectUpdate(activeSelect, false, apply, nil)
	}
	if err := apply(); err != nil {
		return err
	}
	select {
	case cmd.seqNums <- seqNum:
	case <-c.closeCh:
		return c.cancellationErr()
	}

	return nil
}

// ExpungeCommand is an EXPUNGE command.
//
// The caller must fully consume the ExpungeCommand. A simple way to do so is
// to defer a call to FetchCommand.Close.
type ExpungeCommand struct {
	commandBase
	seqNums chan uint32
}

// Next advances to the next expunged message sequence number.
//
// On success, the message sequence number is returned. On error or if there
// are no more messages, 0 is returned. To check the error value, use Close.
func (cmd *ExpungeCommand) Next() uint32 {
	return <-cmd.seqNums
}

// Close releases the command.
//
// Calling Close unblocks the IMAP client decoder and lets it read the next
// responses. Next will always return nil after Close.
func (cmd *ExpungeCommand) Close() error {
	for cmd.Next() != 0 {
		// ignore
	}
	return cmd.wait()
}

// Collect accumulates expunged sequence numbers into a list.
//
// This is equivalent to calling Next repeatedly and then Close.
func (cmd *ExpungeCommand) Collect() ([]uint32, error) {
	var l []uint32
	for {
		seqNum := cmd.Next()
		if seqNum == 0 {
			break
		}
		l = append(l, seqNum)
	}
	return l, cmd.Close()
}
