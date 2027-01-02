package imapserver

import (
	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/internal/imapwire"
)

func (c *Conn) handleCopy(tag string, dec *imapwire.Decoder, numKind NumKind) error {
	numSet, dest, err := readCopy(numKind, dec)
	if err != nil {
		return err
	}
	if err := c.checkState(imap.ConnStateSelected); err != nil {
		return err
	}
	data, err := c.session.Copy(c.ctx, numSet, dest)
	if err != nil {
		return err
	}

	cmdName := "COPY"
	if numKind == NumKindUID {
		cmdName = "UID COPY"
	}
	enc, err := c.pollForTaggedOK(cmdName)
	if err != nil {
		return err
	}
	defer enc.end()
	return writeCopyOK(enc, tag, data)
}

func (c *Conn) writeCopyOK(tag string, data *imap.CopyData) error {
	enc := newResponseEncoder(c)
	defer enc.end()
	return writeCopyOK(enc, tag, data)
}

func writeCopyOK(enc *responseEncoder, tag string, data *imap.CopyData) error {
	// The mutation already completed. Invalid advisory data must not turn it
	// into a failure or corrupt the response stream; omit COPYUID instead.
	if err := enc.prepareTaggedResponse(tag, &imap.StatusResponse{Type: imap.StatusResponseTypeOK}, true, false); err != nil {
		return err
	}

	if tag == "" {
		tag = "*"
	}

	enc.Atom(tag).SP().Atom("OK").SP()
	if data != nil && data.UIDValidity != 0 && data.UIDMapping.Validate() == nil {
		enc.Special('[')
		enc.Atom("COPYUID").SP().Number(data.UIDValidity).SP().UIDMapping(data.UIDMapping)
		enc.Special(']').SP()
	}
	enc.Text("COPY completed")
	return enc.CRLF()
}

func readCopy(numKind NumKind, dec *imapwire.Decoder) (numSet imap.NumSet, dest string, err error) {
	if !dec.ExpectSP() || !dec.ExpectNumSet(numKind.wire(), &numSet) || !dec.ExpectSP() || !dec.ExpectMailbox(&dest) || !dec.ExpectCRLF() {
		return nil, "", dec.Err()
	}
	return numSet, dest, nil
}
