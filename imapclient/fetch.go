package imapclient

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	netmail "net/mail"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-message/mail"
	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/internal"
	"github.com/migadu/go-imap/internal/imapwire"
)

var errLiteralTooLarge = errors.New("imapclient: literal exceeds MaxLiteralSize")

var errFetchBufferTooLarge = errors.New("imapclient: buffered FETCH data exceeds MaxFetchBufferSize")

var errFetchMessageReleased = errors.New("imapclient: unsolicited FETCH message used after its UnilateralDataHandler.Fetch callback returned")

// Empty bodies and metadata need a bound independent of the payload budget.
const maxFetchBufferedItems = 4096

// boundedBuf is a Writer that grows a byte slice up to a maximum size.
type boundedBuf struct {
	buf *[]byte
	max int64
}

func (b *boundedBuf) Write(p []byte) (n int, err error) {
	if int64(len(*b.buf))+int64(len(p)) > b.max {
		return 0, errLiteralTooLarge
	}
	*b.buf = append(*b.buf, p...)
	return len(p), nil
}

// Fetch sends a FETCH command.
//
// The caller must fully consume the FetchCommand. A simple way to do so is to
// defer a call to FetchCommand.Close.
//
// A nil options pointer is equivalent to a zero options value.
//
// With imap.SearchRes(), the server resolves the saved set. Its membership may
// be unknown to the client, so any UID-bearing FETCH response may be attributed
// to this command while it is pending. Avoid pipelining it with other FETCH or
// STORE commands; see UnilateralDataHandler.Fetch for notifications.
func (c *Client) Fetch(numSet imap.NumSet, options *imap.FetchOptions) *FetchCommand {
	if options == nil {
		options = new(imap.FetchOptions)
	}

	numKind := imapwire.NumSetKind(numSet)

	// RFC 7162 §3.2.6: the VANISHED FETCH modifier is only valid on a UID FETCH
	// and only together with CHANGEDSINCE. Reject the misuse here, before
	// touching the wire, instead of emitting a command the server is required
	// to answer with BAD.
	if options.Vanished && (numKind != imapwire.NumKindUID || options.ChangedSince == 0) {
		done := make(chan struct{})
		close(done)
		msgs := make(chan *FetchMessageData)
		close(msgs)
		return &FetchCommand{
			commandBase: commandBase{
				done: done,
				err:  fmt.Errorf("imapclient: the VANISHED FETCH modifier requires a UID FETCH with CHANGEDSINCE (RFC 7162 §3.2.6)"),
			},
			numSet: numSet,
			msgs:   msgs,
			opts:   &c.options,
		}
	}

	cmd := &FetchCommand{
		numSet: numSet,
		msgs:   make(chan *FetchMessageData, 128),
		opts:   &c.options,
	}
	enc := c.beginCommand(uidCmdName("FETCH", numKind), cmd)
	enc.SP().NumSet(numSet).SP()
	writeFetchItems(enc.Encoder, numKind, options)
	// RFC 4466 §2.2 / RFC 7162 §6: both CHANGEDSINCE and VANISHED are
	// fetch-modifier items and must appear inside the parenthesised
	// fetch-modifiers group: (CHANGEDSINCE n [VANISHED]). VANISHED is only
	// reachable here once the validation above has passed, i.e. a UID FETCH
	// carrying CHANGEDSINCE.
	if options.ChangedSince != 0 {
		enc.SP().Special('(').Atom("CHANGEDSINCE").SP().ModSeq(options.ChangedSince)
		if options.Vanished {
			enc.SP().Atom("VANISHED")
		}
		enc.Special(')')
	}
	enc.end()
	return cmd
}

// hasFetchItems reports whether options select at least one data item, i.e.
// whether writeFetchItems would produce a non-empty list.
func hasFetchItems(options *imap.FetchOptions) bool {
	if options == nil {
		return false
	}
	return options.UID || options.BodyStructure != nil || options.Envelope ||
		options.Flags || options.InternalDate || options.RFC822Size ||
		options.ModSeq || options.Preview != nil || len(options.BodySection) > 0 ||
		len(options.BinarySection) > 0 || len(options.BinarySectionSize) > 0
}

func writeFetchItems(enc *imapwire.Encoder, numKind imapwire.NumKind, options *imap.FetchOptions) {
	listEnc := enc.BeginList()

	// Ensure we request UID as the first data item for UID FETCH, to be safer.
	// We want to get it before any literal.
	if options.UID || numKind == imapwire.NumKindUID {
		listEnc.Item().Atom("UID")
	}

	m := map[string]bool{
		"BODY":          options.BodyStructure != nil && !options.BodyStructure.Extended,
		"BODYSTRUCTURE": options.BodyStructure != nil && options.BodyStructure.Extended,
		"ENVELOPE":      options.Envelope,
		"FLAGS":         options.Flags,
		"INTERNALDATE":  options.InternalDate,
		"RFC822.SIZE":   options.RFC822Size,
		"MODSEQ":        options.ModSeq,
	}
	for k, req := range m {
		if req {
			listEnc.Item().Atom(k)
		}
	}
	if options.Preview != nil {
		item := listEnc.Item().Atom("PREVIEW")
		if options.Preview.Lazy {
			item.SP().Special('(').Atom("LAZY").Special(')')
		}
	}

	for _, bs := range options.BodySection {
		writeFetchItemBodySection(listEnc.Item(), bs)
	}
	for _, bs := range options.BinarySection {
		writeFetchItemBinarySection(listEnc.Item(), bs)
	}
	for _, bss := range options.BinarySectionSize {
		writeFetchItemBinarySectionSize(listEnc.Item(), bss)
	}

	listEnc.End()
}

func writeFetchItemBodySection(enc *imapwire.Encoder, item *imap.FetchItemBodySection) {
	enc.Atom("BODY")
	if item.Peek {
		enc.Atom(".PEEK")
	}
	enc.Special('[')
	writeSectionPart(enc, item.Part)
	if len(item.Part) > 0 && item.Specifier != imap.PartSpecifierNone {
		enc.Special('.')
	}
	if item.Specifier != imap.PartSpecifierNone {
		enc.Atom(string(item.Specifier))

		var headerList []string
		if len(item.HeaderFields) > 0 {
			headerList = item.HeaderFields
			enc.Atom(".FIELDS")
		} else if len(item.HeaderFieldsNot) > 0 {
			headerList = item.HeaderFieldsNot
			enc.Atom(".FIELDS.NOT")
		}

		if len(headerList) > 0 {
			enc.SP().List(len(headerList), func(i int) {
				// header-fld-name is an astring, so a quoted name is legal, but
				// some servers only handle the atom form: mailo.com answers
				// BODY[HEADER.FIELDS ("Message-ID")] with an empty body while
				// answering the unquoted form correctly.
				// See https://github.com/emersion/go-imap/pull/589
				enc.AString(headerList[i])
			})
		}
	}
	enc.Special(']')
	writeSectionPartial(enc, item.Partial)
}

func writeFetchItemBinarySection(enc *imapwire.Encoder, item *imap.FetchItemBinarySection) {
	enc.Atom("BINARY")
	if item.Peek {
		enc.Atom(".PEEK")
	}
	enc.Special('[')
	writeSectionPart(enc, item.Part)
	enc.Special(']')
	writeSectionPartial(enc, item.Partial)
}

func writeFetchItemBinarySectionSize(enc *imapwire.Encoder, item *imap.FetchItemBinarySectionSize) {
	enc.Atom("BINARY.SIZE")
	enc.Special('[')
	writeSectionPart(enc, item.Part)
	enc.Special(']')
}

func writeSectionPart(enc *imapwire.Encoder, part []int) {
	if len(part) == 0 {
		return
	}

	var l []string
	for _, num := range part {
		l = append(l, fmt.Sprintf("%v", num))
	}
	enc.Atom(strings.Join(l, "."))
}

func writeSectionPartial(enc *imapwire.Encoder, partial *imap.SectionPartial) {
	if partial == nil {
		return
	}
	enc.Special('<').Number64(partial.Offset).Special('.').Number64(partial.Size).Special('>')
}

// FetchCommand is a FETCH command.
type FetchCommand struct {
	commandBase

	numSet     imap.NumSet
	recvSeqSet imap.SeqSet
	recvUIDSet imap.UIDSet
	star       uint32 // resolved * in the command's number space, or zero until seen

	conditionalStore bool // STORE with UNCHANGEDSINCE, including explicit zero

	// modified holds the messages reported by a MODIFIED response code
	// (RFC 7162 §3.1.3) on the tagged completion of a conditional STORE. It is
	// set by the response reader before the command completes; see
	// FetchCommand.Modified.
	modified imap.NumSet

	msgs chan *FetchMessageData
	prev *FetchMessageData
	opts *Options
}

// wantsMessage is shared by the streaming decision and final routing.
// Contains knows the numeric part of n:* but cannot resolve * itself. The
// last sequence number identifies both the last message and the highest UID,
// including when n exceeds that UID (RFC 9051 §9). Once delivered, * cannot
// move to another message if an EXISTS arrives before tagged completion.
func (cmd *FetchCommand) wantsMessage(seqNum uint32, uid imap.UID, last bool) bool {
	var matches bool
	switch set := cmd.numSet.(type) {
	case imap.SeqSet:
		if seqNum == 0 || cmd.recvSeqSet.Contains(seqNum) || (cmd.star != 0 && seqNum > cmd.star) {
			return false
		}
		matches = set.Contains(seqNum)
	case imap.UIDSet:
		if uid == 0 || cmd.recvUIDSet.Contains(uid) || (cmd.star != 0 && uint32(uid) > cmd.star) {
			return false
		}
		// SEARCHRES is an opaque server-side set, not an empty numeric set.
		if imap.IsSearchRes(set) {
			return true
		}
		matches = set.Contains(uid)
	default:
		return false
	}
	return matches || (last && cmd.star == 0 && cmd.numSet.Dynamic())
}

func (cmd *FetchCommand) recvMessage(seqNum uint32, uid imap.UID, last bool) bool {
	if !cmd.wantsMessage(seqNum, uid, last) {
		return false
	}
	num := seqNum
	if _, ok := cmd.numSet.(imap.UIDSet); ok {
		cmd.recvUIDSet.AddNum(uid)
		num = uint32(uid)
	} else {
		cmd.recvSeqSet.AddNum(seqNum)
	}
	if last && cmd.star == 0 && !imap.IsSearchRes(cmd.numSet) && cmd.numSet.Dynamic() {
		cmd.star = num
	}
	return true
}

// Next advances to the next message.
//
// On success, the message is returned. On error or if there are no more
// messages, nil is returned. To check the error value, use Close.
func (cmd *FetchCommand) Next() *FetchMessageData {
	if cmd.prev != nil {
		cmd.prev.discard()
	}
	cmd.prev = <-cmd.msgs
	return cmd.prev
}

// Close releases the command.
//
// Calling Close unblocks the IMAP client decoder and lets it read the next
// responses. Next will always return nil after Close.
func (cmd *FetchCommand) Close() error {
	for cmd.Next() != nil {
		// ignore
	}
	return cmd.wait()
}

// Collect accumulates message data into a list.
//
// This method will read and store message contents in memory. This is
// acceptable when the message contents have a reasonable size, but may not be
// suitable when fetching e.g. attachments.
//
// This is equivalent to calling Next repeatedly and then Close.
func (cmd *FetchCommand) Collect() ([]*FetchMessageBuffer, error) {
	defer cmd.Close()

	var l []*FetchMessageBuffer
	for {
		msg := cmd.Next()
		if msg == nil {
			break
		}

		buf, err := msg.Collect()
		if err != nil {
			return l, err
		}

		l = append(l, buf)
	}
	return l, cmd.Close()
}

func matchFetchItemBodySection(cmd, resp *imap.FetchItemBodySection) bool {
	if cmd.Specifier != resp.Specifier {
		return false
	}

	if !intSliceEqual(cmd.Part, resp.Part) {
		return false
	}
	if !stringSliceEqualFold(cmd.HeaderFields, resp.HeaderFields) {
		return false
	}
	if !stringSliceEqualFold(cmd.HeaderFieldsNot, resp.HeaderFieldsNot) {
		return false
	}

	if (cmd.Partial == nil) != (resp.Partial == nil) {
		return false
	}
	if cmd.Partial != nil && cmd.Partial.Offset != resp.Partial.Offset {
		return false
	}

	// Ignore Partial.Size and Peek: these are not echoed back by the server
	return true
}

func matchFetchItemBinarySection(cmd, resp *imap.FetchItemBinarySection) bool {
	// Ignore Partial and Peek: these are not echoed back by the server
	return intSliceEqual(cmd.Part, resp.Part)
}

func intSliceEqual(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func stringSliceEqualFold(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !imapwire.EqualFoldASCII(a[i], b[i]) {
			return false
		}
	}
	return true
}

// FetchMessageData contains a message's FETCH data.
type FetchMessageData struct {
	SeqNum uint32

	items chan FetchItemData
	prev  FetchItemData
	opts  *Options
	// release returns the bytes buffered to route this response to the
	// client's budget; it runs once the message has been consumed.
	release func()

	// mu serializes reading the message, its literals included, with
	// releaseAfterCallback, which may run while a worker still holds it.
	mu sync.Mutex
	// released is set once an unsolicited message's callback has returned.
	released bool
	// err is why the response ended before its closing parenthesis, if it
	// did. The reader sets it before closing items.
	err error
}

// Next advances to the next data item for this message.
//
// If there is one or more data items left, the next item is returned.
// Otherwise nil is returned.
func (data *FetchMessageData) Next() FetchItemData {
	data.mu.Lock()
	defer data.mu.Unlock()
	if data.released {
		return nil
	}
	return data.next()
}

// next is Next with data.mu held.
func (data *FetchMessageData) next() FetchItemData {
	if d, ok := data.prev.(discarder); ok {
		d.discard()
	}

	item := <-data.items
	data.prev = item
	if item == nil && data.release != nil {
		data.release()
		data.release = nil
	}
	return item
}

func (data *FetchMessageData) discard() {
	for {
		if item := data.Next(); item == nil {
			break
		}
	}
}

// releaseAfterCallback ends an unsolicited message once its
// UnilateralDataHandler.Fetch callback has returned. It drains whatever the
// callback left unread, so the reader can go on, and makes any later use fail
// with errFetchMessageReleased rather than race with the drain (issue #83).
func (data *FetchMessageData) releaseAfterCallback() {
	data.mu.Lock()
	defer data.mu.Unlock()
	data.released = true
	for data.next() != nil {
	}
}

// Collect accumulates message data into a struct.
//
// This method will read and store message contents in memory. This is
// acceptable when the message contents have a reasonable size, but may not be
// suitable when fetching e.g. attachments.
func (data *FetchMessageData) Collect() (*FetchMessageBuffer, error) {
	defer data.discard()

	buf := &FetchMessageBuffer{SeqNum: data.SeqNum, opts: data.opts}
	for {
		item := data.Next()
		if item == nil {
			break
		}
		if err := buf.populateItemData(item); err != nil {
			return buf, err
		}
	}
	data.mu.Lock()
	released := data.released
	data.mu.Unlock()
	if released {
		return buf, errFetchMessageReleased
	}
	// items is closed: the reader is done with the message. A response that
	// failed part-way leaves a message with items missing, which must not
	// pass for a whole one (issue #119).
	if data.err != nil {
		return buf, fmt.Errorf("imapclient: incomplete FETCH message: %w", data.err)
	}
	return buf, nil
}

// FetchItemData contains a message's FETCH item data.
type FetchItemData interface {
	fetchItemData()
}

var (
	_ FetchItemData = FetchItemDataBodySection{}
	_ FetchItemData = FetchItemDataBinarySection{}
	_ FetchItemData = FetchItemDataFlags{}
	_ FetchItemData = FetchItemDataEnvelope{}
	_ FetchItemData = FetchItemDataInternalDate{}
	_ FetchItemData = FetchItemDataRFC822Size{}
	_ FetchItemData = FetchItemDataUID{}
	_ FetchItemData = FetchItemDataBodyStructure{}
	_ FetchItemData = FetchItemDataPreview{}
)

type discarder interface {
	discard()
}

var (
	_ discarder = FetchItemDataBodySection{}
	_ discarder = FetchItemDataBinarySection{}
)

// FetchItemDataBodySection holds data returned by FETCH BODY[].
//
// Literal might be nil.
type FetchItemDataBodySection struct {
	Section *imap.FetchItemBodySection
	Literal imap.LiteralReader
}

func (FetchItemDataBodySection) fetchItemData() {}

func (item FetchItemDataBodySection) discard() {
	discardLiteral(item.Literal)
}

// MatchCommand checks whether a section returned by the server in a response
// is compatible with a section requested by the client in a command.
func (dataItem *FetchItemDataBodySection) MatchCommand(item *imap.FetchItemBodySection) bool {
	return matchFetchItemBodySection(item, dataItem.Section)
}

// FetchItemDataBinarySection holds data returned by FETCH BINARY[].
//
// Literal might be nil.
type FetchItemDataBinarySection struct {
	Section *imap.FetchItemBinarySection
	Literal imap.LiteralReader
}

func (FetchItemDataBinarySection) fetchItemData() {}

func (item FetchItemDataBinarySection) discard() {
	discardLiteral(item.Literal)
}

// discardLiteral reads lit to its end. FetchMessageData.next calls it with the
// message's mu held, so a fetchLiteralReader is drained without taking it.
func discardLiteral(lit imap.LiteralReader) {
	if lit, ok := lit.(*fetchLiteralReader); ok {
		lit.drain()
		return
	}
	if lit != nil {
		io.Copy(io.Discard, lit)
	}
}

// MatchCommand checks whether a section returned by the server in a response
// is compatible with a section requested by the client in a command.
func (dataItem *FetchItemDataBinarySection) MatchCommand(item *imap.FetchItemBinarySection) bool {
	return matchFetchItemBinarySection(item, dataItem.Section)
}

// FetchItemDataFlags holds data returned by FETCH FLAGS.
type FetchItemDataFlags struct {
	Flags []imap.Flag
}

func (FetchItemDataFlags) fetchItemData() {}

// FetchItemDataEnvelope holds data returned by FETCH ENVELOPE.
type FetchItemDataEnvelope struct {
	Envelope *imap.Envelope
}

func (FetchItemDataEnvelope) fetchItemData() {}

// FetchItemDataInternalDate holds data returned by FETCH INTERNALDATE.
type FetchItemDataInternalDate struct {
	Time time.Time
}

func (FetchItemDataInternalDate) fetchItemData() {}

// FetchItemDataRFC822Size holds data returned by FETCH RFC822.SIZE.
type FetchItemDataRFC822Size struct {
	Size int64
}

func (FetchItemDataRFC822Size) fetchItemData() {}

// FetchItemDataUID holds data returned by FETCH UID.
type FetchItemDataUID struct {
	UID imap.UID
}

func (FetchItemDataUID) fetchItemData() {}

// FetchItemDataBodyStructure holds data returned by FETCH BODYSTRUCTURE or
// FETCH BODY.
type FetchItemDataBodyStructure struct {
	BodyStructure imap.BodyStructure
	IsExtended    bool // True if BODYSTRUCTURE, false if BODY
}

func (FetchItemDataBodyStructure) fetchItemData() {}

// FetchItemDataBinarySectionSize holds data returned by FETCH BINARY.SIZE[].
type FetchItemDataBinarySectionSize struct {
	Part []int
	Size uint32
}

func (FetchItemDataBinarySectionSize) fetchItemData() {}

// MatchCommand checks whether a section size returned by the server in a
// response is compatible with a section size requested by the client in a
// command.
func (data *FetchItemDataBinarySectionSize) MatchCommand(item *imap.FetchItemBinarySectionSize) bool {
	return intSliceEqual(item.Part, data.Part)
}

// FetchItemDataModSeq holds data returned by FETCH MODSEQ.
//
// This requires the CONDSTORE extension.
type FetchItemDataModSeq struct {
	ModSeq uint64
}

func (FetchItemDataModSeq) fetchItemData() {}

// FetchItemDataPreview holds data returned by FETCH PREVIEW.
//
// This requires the PREVIEW extension (RFC 8970).
type FetchItemDataPreview struct {
	// Preview is nil when the server answered NIL: the preview was not
	// readily available for a PREVIEW (LAZY) request, and may be asked for
	// again without LAZY. An empty string means the message has no preview.
	Preview *string
}

func (FetchItemDataPreview) fetchItemData() {}

// FetchBodySectionBuffer is a buffer for the data returned by
// FetchItemBodySection.
type FetchBodySectionBuffer struct {
	Section *imap.FetchItemBodySection
	Bytes   []byte
}

// FetchBinarySectionBuffer is a buffer for the data returned by
// FetchItemBinarySection.
type FetchBinarySectionBuffer struct {
	Section *imap.FetchItemBinarySection
	Bytes   []byte
}

// FetchMessageBuffer is a buffer for the data returned by FetchMessageData.
//
// The SeqNum field is always populated. All remaining fields are optional.
type FetchMessageBuffer struct {
	SeqNum            uint32
	Flags             []imap.Flag
	Envelope          *imap.Envelope
	InternalDate      time.Time
	RFC822Size        int64
	UID               imap.UID
	BodyStructure     imap.BodyStructure
	BodySection       []FetchBodySectionBuffer
	BinarySection     []FetchBinarySectionBuffer
	BinarySectionSize []FetchItemDataBinarySectionSize
	ModSeq            uint64 // requires CONDSTORE
	// Preview is nil if the server answered NIL or sent no preview; see
	// FetchItemDataPreview. Requires PREVIEW.
	Preview *string

	opts *Options
}

func (buf *FetchMessageBuffer) populateItemData(item FetchItemData) error {
	switch item := item.(type) {
	case FetchItemDataBodySection:
		var b []byte
		if item.Literal != nil {
			max := buf.opts.maxLiteralSize()
			if item.Literal.Size() > max {
				return errLiteralTooLarge
			}
			// Start non-nil: a zero-length literal writes nothing, and the Find
			// helpers return nil only for a section the response does not carry.
			b = []byte{}
			bounded := &boundedBuf{buf: &b, max: max}
			_, err := io.Copy(bounded, item.Literal)
			if err != nil {
				return err
			}
		}
		buf.BodySection = append(buf.BodySection, FetchBodySectionBuffer{
			Section: item.Section,
			Bytes:   b,
		})
	case FetchItemDataBinarySection:
		var b []byte
		if item.Literal != nil {
			max := buf.opts.maxLiteralSize()
			if item.Literal.Size() > max {
				return errLiteralTooLarge
			}
			// Start non-nil: a zero-length literal writes nothing, and the Find
			// helpers return nil only for a section the response does not carry.
			b = []byte{}
			bounded := &boundedBuf{buf: &b, max: max}
			_, err := io.Copy(bounded, item.Literal)
			if err != nil {
				return err
			}
		}
		buf.BinarySection = append(buf.BinarySection, FetchBinarySectionBuffer{
			Section: item.Section,
			Bytes:   b,
		})
	case FetchItemDataFlags:
		buf.Flags = item.Flags
	case FetchItemDataEnvelope:
		buf.Envelope = item.Envelope
	case FetchItemDataInternalDate:
		buf.InternalDate = item.Time
	case FetchItemDataRFC822Size:
		buf.RFC822Size = item.Size
	case FetchItemDataUID:
		buf.UID = item.UID
	case FetchItemDataBodyStructure:
		buf.BodyStructure = item.BodyStructure
	case FetchItemDataBinarySectionSize:
		buf.BinarySectionSize = append(buf.BinarySectionSize, item)
	case FetchItemDataModSeq:
		buf.ModSeq = item.ModSeq
	case FetchItemDataPreview:
		buf.Preview = item.Preview
	default:
		panic(fmt.Errorf("unsupported fetch item data %T", item))
	}
	return nil
}

// FindBodySection returns the contents of a requested body section.
//
// If the body section is not found, nil is returned.
func (buf *FetchMessageBuffer) FindBodySection(section *imap.FetchItemBodySection) []byte {
	for _, s := range buf.BodySection {
		if matchFetchItemBodySection(section, s.Section) {
			return s.Bytes
		}
	}
	return nil
}

// FindBinarySection returns the contents of a requested binary section.
//
// If the binary section is not found, nil is returned.
func (buf *FetchMessageBuffer) FindBinarySection(section *imap.FetchItemBinarySection) []byte {
	for _, s := range buf.BinarySection {
		if matchFetchItemBinarySection(section, s.Section) {
			return s.Bytes
		}
	}
	return nil
}

// FindBinarySectionSize returns a requested binary section size.
//
// If the binary section size is not found, false is returned.
func (buf *FetchMessageBuffer) FindBinarySectionSize(part []int) (uint32, bool) {
	for _, s := range buf.BinarySectionSize {
		if intSliceEqual(part, s.Part) {
			return s.Size, true
		}
	}
	return 0, false
}

func (c *Client) handleFetch(seqNum uint32) (err error) {
	dec := c.dec

	items := make(chan FetchItemData, 32)
	// bufferedBytes counts this response's share of the client-wide budget.
	// Once the message is handed over, its consumer returns it (msg.release);
	// until then it is returned here.
	var bufferedBytes int64
	released := false
	owned := false
	var msg *FetchMessageData
	defer func() {
		if !owned {
			msg.err = err
		}
		close(items)
		if !released && bufferedBytes > 0 {
			c.releaseFetchBuffer(bufferedBytes)
		}
	}()

	msg = &FetchMessageData{SeqNum: seqNum, items: items, opts: &c.options}

	// Whether the message is dropped, whether or not a pending FETCH or STORE
	// asked for it: with no mailbox selected, there is no message it can be
	// about. Decided once: the state cannot change while the response is
	// read.
	ignored := c.ignoresMailboxData()

	// UID FETCH responses may put their UID after body literals. Until the
	// UID is known, keep the data private instead of assigning it to an
	// arbitrary command (or treating it as unsolicited). A pending
	// sequence-number FETCH that still expects this number claims the
	// response by it (handleMsg), so it streams as before (issue #82) --
	// but only if no UID command was sent before it. RFC 9051 §5.5 forbids
	// sending a sequence-number command while a UID command is in progress;
	// if a caller does anyway, the response stays with the earlier UID
	// command. The scan below visits commands in the order they were sent.
	// Use the mailbox at response time, after any preceding EXISTS,
	// EXPUNGE or VANISHED. Both routing decisions use the same view.
	mbox := c.Mailbox()
	last := mbox != nil && seqNum != 0 && seqNum == mbox.NumMessages
	var uidPending, seqClaimed bool
	c.findPendingCmdFunc(func(cmd command) bool {
		if isSelectionBarrier(cmd) {
			return true
		}
		fetch, ok := cmd.(*FetchCommand)
		if !ok {
			return false
		}
		switch fetch.numSet.(type) {
		case imap.UIDSet:
			uidPending = true
		case imap.SeqSet:
			if !uidPending && fetch.wantsMessage(seqNum, 0, last) {
				seqClaimed = true
			}
		}
		return false
	})
	needsUID := uidPending && !seqClaimed && !ignored
	var uid imap.UID
	var flags []imap.Flag
	var modSeq uint64
	selectCmd := c.activeSelectCmd()
	var provisionalCmd *SelectCommand
	if selectCmd != nil && c.State() == imap.ConnStateSelected {
		provisionalCmd = selectCmd
	}
	if selectCmd != nil && !selectCmd.qresync {
		selectCmd = nil
	}
	handled := false
	shouldBuffer := func() bool { return !handled && (provisionalCmd != nil || (needsUID && uid == 0)) }
	shouldBufferMetadata := func() bool { return shouldBuffer() || (!handled && selectCmd != nil) }
	reserve := func(size int64) error {
		// One response can never hold more than the whole budget.
		if size > c.options.maxFetchBufferSize()-bufferedBytes {
			return errFetchBufferTooLarge
		}
		// Messages still holding buffered data, unconsumed, may leave too
		// little of it: wait for them, as a streamed literal waits for its
		// reader. A message whose data fits does not hold the reader up.
		var err error
		if provisionalCmd != nil {
			// These bytes cannot be released before a later response resolves
			// the selection. Waiting on our own journal would deadlock.
			err = c.tryAcquireFetchBuffer(size)
		} else {
			err = c.acquireFetchBuffer(size)
		}
		if err != nil {
			return err
		}
		bufferedBytes += size
		return nil
	}

	// Metadata can contain literals too. Count them before the decoder
	// buffers them, retaining its separate per-literal and syntax limits.
	// BODY/BINARY are counted below, including their quoted-string forms.
	readingBody := false
	previousCheck := dec.CheckLiteralFunc
	dec.CheckLiteralFunc = func(size int64) error {
		if previousCheck != nil {
			if err := previousCheck(size); err != nil {
				return err
			}
		}
		if shouldBufferMetadata() && !readingBody {
			return reserve(size)
		}
		return nil
	}
	defer func() { dec.CheckLiteralFunc = previousCheck }()

	handleMsg := func() error {
		if handled {
			return nil
		}
		if n := bufferedBytes; n > 0 {
			msg.release = func() { c.releaseFetchBuffer(n) }
		}

		if ignored {
			handled = true
			released = true
			go msg.discard()
			return nil
		}

		// Check if this is a QRESYNC SELECT response
		if selectCmd != nil && uid != 0 && modSeq != 0 {
			// This is a Modified message during QRESYNC SELECT
			// Note: flags can be empty (nil), so we only check uid and modSeq
			selectCmd.data.Modified = append(selectCmd.data.Modified, imap.SelectModifiedData{
				SeqNum: seqNum,
				UID:    uid,
				Flags:  flags,
				ModSeq: modSeq,
			})
			handled = true
			released = true
			go msg.discard() // Discard remaining data
			return nil
		}

		pending := c.findPendingCmdFunc(func(anyCmd command) bool {
			if isSelectionBarrier(anyCmd) {
				return true
			}
			cmd, ok := anyCmd.(*FetchCommand)
			if !ok {
				return false
			}

			// Note: an unsolicited FETCH (a NOTIFY FlagChange for the
			// selected mailbox, RFC 5465 §5.1) for a message inside this
			// command's set is indistinguishable from the command's own
			// response at this point — the items have not been read yet, and
			// FLAGS legitimately accompany requested data items (a FETCH that
			// implicitly sets \Seen reports it the same way). It is therefore
			// attributed to the command; see UnilateralDataHandler.Fetch.

			return cmd.recvMessage(seqNum, uid, last)
		})
		if cmd, ok := pending.(*FetchCommand); ok {
			select {
			case cmd.msgs <- msg:
			case <-c.closeCh:
				return net.ErrClosed
			}
		} else if handler := c.options.unilateralDataHandler().Fetch; handler != nil {
			go func() {
				defer msg.releaseAfterCallback()
				handler(msg)
			}()
		} else {
			go msg.discard()
		}

		// The consumer owns the buffered budget only after delivery succeeds.
		// A cancelled send leaves this response private, so the defer above
		// must release its bytes instead.
		released = true
		handled = true
		return nil
	}

	type pendingItem struct {
		data FetchItemData
		done chan struct{}
	}
	var buffered []pendingItem
	sendItem := func(item pendingItem) error {
		if item.done != nil {
			c.setReadTimeout(c.options.literalTimeout())
			defer c.setReadTimeout(c.options.responseTimeout())
		}
		select {
		case items <- item.data:
		case <-c.closeCh:
			return net.ErrClosed
		}
		if item.done != nil {
			// Buffered bodies retain streaming's backpressure: don't let the
			// message queue accumulate another full buffer per response.
			select {
			case <-item.done:
			case <-c.closeCh:
				return net.ErrClosed
			}
		}
		return nil
	}
	flushBuffered := func() error {
		for i, item := range buffered {
			if err := sendItem(item); err != nil {
				return err
			}
			buffered[i] = pendingItem{}
		}
		buffered = nil
		// Delivery can wait for the caller when more than a channel's worth
		// of metadata precedes UID, even without any literal payload.
		c.setReadTimeout(c.options.responseTimeout())
		return nil
	}
	finish := func() error {
		if provisionalCmd != nil {
			modified := selectCmd != nil && uid != 0 && modSeq != 0
			if modified {
				selectCmd.data.Modified = append(selectCmd.data.Modified, imap.SelectModifiedData{
					SeqNum: seqNum, UID: uid, Flags: flags, ModSeq: modSeq,
				})
				selectCmd.recorded = true
			}
			handler := c.options.unilateralDataHandler().Fetch
			if handler == nil {
				// No callback can use this message: only SelectData is retained.
				return nil
			}
			// Every literal has already been consumed. A closed, sufficiently
			// sized channel preserves item order and duplicate attributes, and
			// can be drained without needing the network reader again.
			ownedItems := make(chan FetchItemData, len(buffered))
			for _, item := range buffered {
				ownedItems <- item.data
			}
			close(ownedItems)
			msg.items = ownedItems
			if n := bufferedBytes; n > 0 {
				msg.release = func() { c.releaseFetchBuffer(n) }
			}
			owned, released = true, true
			transferred := false
			syntax, _ := c.dec.ReadCount() // literals are already in bufferedBytes
			return c.deferSelectUpdateSize(provisionalCmd, modified, func() error {
				err := c.runUnilateralHandler(func() {
					defer msg.releaseAfterCallback()
					handler(msg)
				})
				if err != nil {
					// Cancellation may have prevented the callback from starting.
					msg.releaseAfterCallback()
				}
				transferred = true
				return err
			}, func() {
				if !transferred {
					msg.releaseAfterCallback()
				}
			}, syntax+64)
		}
		if err := handleMsg(); err != nil {
			return err
		}
		return flushBuffered()
	}

	numAtts := 0
	emptyLiteral := false
	readItem := func() error {
		emptyLiteral = false

		var attName string
		if !dec.Expect(dec.Func(&attName, isMsgAttNameChar), "msg-att name") {
			return dec.Err()
		}
		attName = imapwire.ToUpperASCII(attName)

		var (
			item FetchItemData
			done chan struct{}
		)
		switch attName {
		case "FLAGS":
			if !dec.ExpectSP() {
				return dec.Err()
			}

			parsedFlags, err := internal.ExpectFlagList(dec)
			if err != nil {
				return err
			}

			flags = parsedFlags
			item = FetchItemDataFlags{Flags: parsedFlags}
		case "ENVELOPE":
			if !dec.ExpectSP() {
				return dec.Err()
			}

			envelope, err := readEnvelope(dec, &c.options)
			if err != nil {
				return fmt.Errorf("in envelope: %w", err)
			}

			item = FetchItemDataEnvelope{Envelope: envelope}
		case "INTERNALDATE":
			if !dec.ExpectSP() {
				return dec.Err()
			}

			t, err := internal.ExpectDateTime(dec)
			if err != nil {
				return err
			}

			item = FetchItemDataInternalDate{Time: t}
		case "RFC822.SIZE":
			var size int64
			if !dec.ExpectSP() || !dec.ExpectNumber64(&size) {
				return dec.Err()
			}

			item = FetchItemDataRFC822Size{Size: size}
		case "UID":
			if !dec.ExpectSP() || !dec.ExpectUID(&uid) {
				return dec.Err()
			}

			item = FetchItemDataUID{UID: uid}
		case "BODY", "BINARY":
			if dec.Special('[') {
				var section interface{}
				switch attName {
				case "BODY":
					var err error
					section, err = readSectionSpec(dec)
					if err != nil {
						return fmt.Errorf("in section-spec: %w", err)
					}
				case "BINARY":
					part, dot, err := readSectionPart(dec)
					if err != nil {
						return fmt.Errorf("in section-binary: %w", err)
					}
					if dot {
						return fmt.Errorf("in section-binary: expected number after dot")
					}
					if !dec.ExpectSpecial(']') {
						return dec.Err()
					}
					binSection := &imap.FetchItemBinarySection{Part: part}
					// RFC 3516 §4.2.2: a partial BINARY response echoes the
					// <origin octet>. Parse it (when present) so callers can
					// observe the offset the server reported.
					offset, err := readPartialOffset(dec)
					if err != nil {
						return fmt.Errorf("in section-binary: %w", err)
					}
					if offset != nil {
						binSection.Partial = &imap.SectionPartial{Offset: *offset}
					}
					section = binSection
				}

				if !dec.ExpectSP() {
					return dec.Err()
				}

				// Ignore literal8 marker, if any
				if attName == "BINARY" {
					dec.Special('~')
				}

				readingBody = true
				lit, _, ok := dec.ExpectNStringReader()
				readingBody = false
				if !ok {
					return dec.Err()
				}

				var fetchLit imap.LiteralReader
				if lit != nil && lit.Size() == 0 {
					// Release the decoder's empty literal now; retain a non-nil
					// reader to distinguish an empty section from NIL. It still
					// needs the callback lifetime guard, but no consumption wait.
					emptyLiteral = true
					if _, err := io.Copy(io.Discard, lit); err != nil {
						return err
					}
					fetchLit = &fetchLiteralReader{LiteralReader: lit, msg: msg}
				} else if lit != nil && provisionalCmd != nil && c.options.unilateralDataHandler().Fetch == nil {
					// Without a callback, a provisional SELECT needs only the
					// UID/FLAGS/MODSEQ summary, not a retained body.
					c.setReadTimeout(c.options.literalTimeout())
					_, err := io.Copy(io.Discard, lit)
					c.setReadTimeout(c.options.responseTimeout())
					if err != nil {
						return err
					}
				} else if lit != nil && shouldBuffer() {
					if err := reserve(lit.Size()); err != nil {
						return err
					}
					b := make([]byte, lit.Size())
					c.setReadTimeout(c.options.literalTimeout())
					_, err := io.ReadFull(lit, b)
					if err == nil {
						// Read through EOF to release the decoder's literal.
						_, err = io.Copy(io.Discard, lit)
					}
					c.setReadTimeout(c.options.responseTimeout())
					if err != nil {
						return err
					}
					done = make(chan struct{})
					fetchLit = &fetchLiteralReader{LiteralReader: bytes.NewReader(b), ch: done, msg: msg}
				} else if lit != nil {
					done = make(chan struct{})
					fetchLit = &fetchLiteralReader{
						LiteralReader: lit,
						ch:            done,
						msg:           msg,
					}
				}

				switch section := section.(type) {
				case *imap.FetchItemBodySection:
					item = FetchItemDataBodySection{
						Section: section,
						Literal: fetchLit,
					}
				case *imap.FetchItemBinarySection:
					item = FetchItemDataBinarySection{
						Section: section,
						Literal: fetchLit,
					}
				}
				break
			}
			if !dec.Expect(attName == "BODY", "'['") {
				return dec.Err()
			}
			fallthrough
		case "BODYSTRUCTURE":
			if !dec.ExpectSP() {
				return dec.Err()
			}

			bodyStruct, err := readBody(dec, &c.options)
			if err != nil {
				return err
			}

			item = FetchItemDataBodyStructure{
				BodyStructure: bodyStruct,
				IsExtended:    attName == "BODYSTRUCTURE",
			}
		case "BINARY.SIZE":
			if !dec.ExpectSpecial('[') {
				return dec.Err()
			}
			part, dot, err := readSectionPart(dec)
			if err != nil {
				return fmt.Errorf("in section-binary: %w", err)
			}
			if dot {
				return fmt.Errorf("in section-binary: expected number after dot")
			}

			var size uint32
			if !dec.ExpectSpecial(']') || !dec.ExpectSP() || !dec.ExpectNumber(&size) {
				return dec.Err()
			}

			item = FetchItemDataBinarySectionSize{
				Part: part,
				Size: size,
			}
		case "MODSEQ":
			if !dec.ExpectSP() || !dec.ExpectSpecial('(') || !dec.ExpectModSeq(&modSeq) || !dec.ExpectSpecial(')') {
				return dec.Err()
			}
			item = FetchItemDataModSeq{ModSeq: modSeq}
		case "PREVIEW":
			if !dec.ExpectSP() {
				return dec.Err()
			}
			// ExpectNString would turn NIL into "", but the two mean different
			// things here: "not available yet" and "no preview".
			var s string
			var preview *string
			if dec.Atom(&s) {
				if !dec.Expect(imapwire.EqualFoldASCII(s, "NIL"), "nstring") {
					return dec.Err()
				}
			} else {
				if !dec.ExpectString(&s) {
					return dec.Err()
				}
				// Don't trust the server to keep RFC 8970's limits.
				s = internal.CleanPreview(s)
				preview = &s
			}
			item = FetchItemDataPreview{Preview: preview}
		default:
			return fmt.Errorf("unsupported msg-att name: %q", attName)
		}

		numAtts++
		if provisionalCmd != nil {
			// Account for item/channel storage as well as literal payloads.
			if err := reserve(64); err != nil {
				return err
			}
		}
		entry := pendingItem{data: item, done: done}
		// A later pipelined UID FETCH must not claim a SELECT's QRESYNC
		// update before all of its UID, MODSEQ and FLAGS have been parsed.
		// Keep metadata private through the end of that response; actual
		// streaming literals retain the normal dispatch path once UID is known.
		if shouldBuffer() || (shouldBufferMetadata() && done == nil) {
			if len(buffered) >= maxFetchBufferedItems {
				return fmt.Errorf("imapclient: buffered FETCH data exceeds %d items", maxFetchBufferedItems)
			}
			buffered = append(buffered, entry)
			return nil
		}
		if len(buffered) != 0 {
			if err := handleMsg(); err != nil {
				return err
			}
			if err := flushBuffered(); err != nil {
				return err
			}
		}
		if numAtts > cap(items) || done != nil {
			// To avoid deadlocking we need to ask the message handler to
			// consume the data
			if err := handleMsg(); err != nil {
				return err
			}
		}
		return sendItem(entry)
	}

	if !dec.ExpectSpecial('(') {
		return dec.Err()
	}
	for {
		// Like Decoder.List, tolerate the extra spaces some servers put
		// around and between attributes. Consume only literal SP bytes.
		for dec.Special(' ') {
		}
		if dec.Special(')') {
			return finish()
		}
		if err := readItem(); err != nil {
			return err
		}
		if dec.Special(')') {
			return finish()
		}
		// Workaround: some servers (e.g. Open-Xchange) omit the SP after an
		// empty literal, e.g. "BODY[HEADER.FIELDS (REFERENCES)] {0}\r\nUID 42".
		// See:
		// https://github.com/emersion/go-imap/issues/774
		if !dec.SP() && !dec.Expect(emptyLiteral, "SP") {
			return dec.Err()
		}
	}
}

// tryAcquireFetchBuffer never waits: provisional SELECT data is held until a
// later response, so a full journal must fail rather than block its decoder.
func (c *Client) tryAcquireFetchBuffer(size int64) error {
	c.fetchBufMutex.Lock()
	defer c.fetchBufMutex.Unlock()
	if size > c.options.maxFetchBufferSize()-c.fetchBufInUse {
		return errFetchBufferTooLarge
	}
	c.fetchBufInUse += size
	return nil
}

// acquireFetchBuffer takes size bytes of the budget shared by every message
// buffered and not yet consumed, waiting until consumers release enough.
func (c *Client) acquireFetchBuffer(size int64) error {
	waited := false
	for {
		c.fetchBufMutex.Lock()
		if c.fetchBufInUse+size <= c.options.maxFetchBufferSize() {
			c.fetchBufInUse += size
			c.fetchBufMutex.Unlock()
			if waited {
				// Time spent waiting on consumers is not a stalled server.
				c.setReadTimeout(c.options.responseTimeout())
			}
			return nil
		}
		if c.fetchBufFreed == nil {
			c.fetchBufFreed = make(chan struct{})
		}
		freed := c.fetchBufFreed
		c.fetchBufMutex.Unlock()

		waited = true
		select {
		case <-freed:
		case <-c.closeCh:
			return net.ErrClosed
		}
	}
}

func (c *Client) releaseFetchBuffer(size int64) {
	c.fetchBufMutex.Lock()
	c.fetchBufInUse -= size
	if c.fetchBufFreed != nil {
		close(c.fetchBufFreed)
		c.fetchBufFreed = nil
	}
	c.fetchBufMutex.Unlock()
}

func isMsgAttNameChar(ch byte) bool {
	return ch != '[' && imapwire.IsAtomChar(ch)
}

func readEnvelope(dec *imapwire.Decoder, options *Options) (*imap.Envelope, error) {
	var envelope imap.Envelope

	if !dec.ExpectSpecial('(') {
		return nil, dec.Err()
	}

	var date, subject string
	if !dec.ExpectNString(&date) || !dec.ExpectSP() || !dec.ExpectNString(&subject) || !dec.ExpectSP() {
		return nil, dec.Err()
	}
	// TODO: handle error
	envelope.Date, _ = netmail.ParseDate(date)
	envelope.Subject, _ = options.decodeText(subject)

	addrLists := []struct {
		name string
		out  *[]imap.Address
	}{
		{"env-from", &envelope.From},
		{"env-sender", &envelope.Sender},
		{"env-reply-to", &envelope.ReplyTo},
		{"env-to", &envelope.To},
		{"env-cc", &envelope.Cc},
		{"env-bcc", &envelope.Bcc},
	}
	for _, addrList := range addrLists {
		l, err := readAddressList(dec, options)
		if err != nil {
			return nil, fmt.Errorf("in %v: %w", addrList.name, err)
		} else if !dec.ExpectSP() {
			return nil, dec.Err()
		}
		*addrList.out = l
	}

	var inReplyTo, messageID string
	if !dec.ExpectNString(&inReplyTo) || !dec.ExpectSP() || !dec.ExpectNString(&messageID) {
		return nil, dec.Err()
	}
	// TODO: handle errors
	envelope.InReplyTo, _ = parseMsgIDList(inReplyTo)
	envelope.MessageID, _ = parseMsgID(messageID)

	if !dec.ExpectSpecial(')') {
		return nil, dec.Err()
	}
	return &envelope, nil
}

func readAddressList(dec *imapwire.Decoder, options *Options) ([]imap.Address, error) {
	var l []imap.Address
	err := dec.ExpectNList(func() error {
		addr, err := readAddress(dec, options)
		if err != nil {
			return err
		}
		l = append(l, *addr)
		return nil
	})
	return l, err
}

func readAddress(dec *imapwire.Decoder, options *Options) (*imap.Address, error) {
	var (
		addr imap.Address
		name string
	)
	ok := dec.ExpectSpecial('(') &&
		dec.ExpectNString(&name) && dec.ExpectSP() &&
		dec.ExpectNString(&addr.Route) && dec.ExpectSP() &&
		dec.ExpectNString(&addr.Mailbox) && dec.ExpectSP() &&
		dec.ExpectNString(&addr.Host) && dec.ExpectSpecial(')')
	if !ok {
		return nil, fmt.Errorf("in address: %w", dec.Err())
	}
	// TODO: handle error
	addr.Name, _ = options.decodeText(name)
	return &addr, nil
}

func parseMsgID(s string) (string, error) {
	var h mail.Header
	h.Set("Message-Id", s)
	return h.MessageID()
}

func parseMsgIDList(s string) ([]string, error) {
	var h mail.Header
	h.Set("In-Reply-To", s)
	return h.MsgIDList("In-Reply-To")
}

// maxBodyStructureDepth bounds how deeply a BODYSTRUCTURE may nest.
//
// A body nests two ways -- a multipart holds bodies, and a message/rfc822 part
// holds one more -- and neither goes through Decoder.List, so the decoder's own
// maxListDepth never sees them. Without a bound here a server can nest as
// deeply as maxResponseSize allows, which is millions of levels, and because
// each level wraps the error below it the failure alone is quadratic.
//
// Real messages nest in single digits. This matches maxListDepth, which bounds
// the equivalent recursion everywhere else in the decoder.
// See https://github.com/emersion/go-imap/issues/574
const maxBodyStructureDepth = 1000

func readBody(dec *imapwire.Decoder, options *Options) (imap.BodyStructure, error) {
	return readBodyDepth(dec, options, 0)
}

func readBodyDepth(dec *imapwire.Decoder, options *Options, depth int) (imap.BodyStructure, error) {
	if depth > maxBodyStructureDepth {
		return nil, fmt.Errorf("body structure nesting too deep (over %v levels)", maxBodyStructureDepth)
	}
	if !dec.ExpectSpecial('(') {
		return nil, dec.Err()
	}

	var (
		mediaType string
		atom      string
		token     string
		bs        imap.BodyStructure
		err       error
	)
	if dec.String(&mediaType) {
		// A body opening with a string is body-type-1part, whose media type is
		// followed by a media subtype -- also a string.
		//
		// Except when it is a multipart that lost all of its children. RFC 9051
		// requires at least one ("1*body SP media-subtype [SP body-ext-mpart]"),
		// but servers do emit an empty alternative as ("ALTERNATIVE" (params)
		// ...), where the leading string is the subtype and what follows is the
		// extension data. Tell them apart by whether a string comes next: it
		// always does in a conformant 1part, and never in this shape.
		// See https://github.com/emersion/go-imap/issues/701
		hasSP := dec.SP()

		var subtype string
		if hasSP && dec.String(&subtype) {
			token = "body-type-1part"
			bs, err = readBodyType1part(dec, mediaType, subtype, options, depth)
		} else {
			token = "body-type-mpart"
			bs, err = readChildlessBodyTypeMpart(dec, mediaType, hasSP, options)
		}
	} else if dec.Atom(&atom) {
		// Some servers (e.g. QQ Mail) send NIL instead of a media type for a
		// single part. Treat it as a single part with an empty media type
		// instead of misinterpreting it as a multipart. Its subtype may be
		// NIL too.
		//
		// The probe is Atom, which reads nothing and records no error when a
		// "(" comes next, as it does for every multipart. ExpectNIL would
		// record one, and the decoder reads nothing more after an error.
		token = "body-type-1part"
		var subtype string
		if !dec.Expect(imapwire.EqualFoldASCII(atom, "NIL"), "media type") || !dec.ExpectSP() || !dec.ExpectNString(&subtype) {
			err = dec.Err()
		} else {
			bs, err = readBodyType1part(dec, "", subtype, options, depth)
		}
	} else {
		token = "body-type-mpart"
		bs, err = readBodyTypeMpart(dec, options, depth)
	}
	if err != nil {
		return nil, fmt.Errorf("in %v: %w", token, err)
	}

	for dec.SP() {
		if !dec.DiscardValue() {
			return nil, dec.Err()
		}
	}

	if !dec.ExpectSpecial(')') {
		return nil, dec.Err()
	}

	return bs, nil
}

// readBodyType1part reads a body-type-1part whose media type and subtype have
// already been consumed by readBody, which needs them to tell a single part
// from a childless multipart.
func readBodyType1part(dec *imapwire.Decoder, typ, subtype string, options *Options, depth int) (*imap.BodyStructureSinglePart, error) {
	bs := imap.BodyStructureSinglePart{Type: typ, Subtype: subtype}

	if !dec.ExpectSP() {
		return nil, dec.Err()
	}
	var err error
	bs.Params, err = readBodyFldParam(dec, options)
	if err != nil {
		return nil, err
	}

	var description string
	if !dec.ExpectSP() || !dec.ExpectNString(&bs.ID) || !dec.ExpectSP() || !dec.ExpectNStringAllowStrayQuotes(&description) || !dec.ExpectSP() || !dec.ExpectNString(&bs.Encoding) || !dec.ExpectSP() || !dec.ExpectBodyFldOctets(&bs.Size) {
		return nil, dec.Err()
	}

	// Content-Transfer-Encoding should always be set, but some non-standard
	// servers leave it NIL. Default to 7bit.
	if bs.Encoding == "" {
		bs.Encoding = "7bit"
	}

	// TODO: handle errors
	bs.Description, _ = options.decodeText(description)

	// Some servers don't include the extra fields for message and text
	// (see https://github.com/emersion/go-imap/issues/557)
	hasSP := dec.SP()
	if !hasSP {
		return &bs, nil
	}

	// message/rfc822 is body-type-msg in both revisions, so the envelope, the
	// nested body structure and the line count always follow. message/global
	// (RFC 6532) is body-type-msg only in RFC 9051: an IMAP4rev1 server emits
	// it as a body-type-basic and goes straight to the extension data. Decide
	// by what actually follows -- an envelope is a parenthesized list, so a '('
	// means the fields are there and anything else means they are not.
	// See https://github.com/emersion/go-imap/issues/741
	if imapwire.EqualFoldASCII(bs.Type, "message") && (imapwire.EqualFoldASCII(bs.Subtype, "rfc822") || imapwire.EqualFoldASCII(bs.Subtype, "global") && dec.NextByteIs('(')) {
		var msg imap.BodyStructureMessageRFC822

		msg.Envelope, err = readEnvelope(dec, options)
		if err != nil {
			return nil, err
		}

		if !dec.ExpectSP() {
			return nil, dec.Err()
		}

		msg.BodyStructure, err = readBodyDepth(dec, options, depth+1)
		if err != nil {
			return nil, err
		}

		if !dec.ExpectSP() || !dec.ExpectBodyFldLines(&msg.NumLines) {
			return nil, dec.Err()
		}

		bs.MessageRFC822 = &msg
		hasSP = false
	} else if imapwire.EqualFoldASCII(bs.Type, "text") {
		var text imap.BodyStructureText

		if !dec.ExpectBodyFldLines(&text.NumLines) {
			return nil, dec.Err()
		}

		bs.Text = &text
		hasSP = false
	}

	if !hasSP {
		hasSP = dec.SP()
	}
	if hasSP {
		bs.Extended, err = readBodyExt1part(dec, options)
		if err != nil {
			return nil, fmt.Errorf("in body-ext-1part: %w", err)
		}
	}

	return &bs, nil
}

func readBodyExt1part(dec *imapwire.Decoder, options *Options) (*imap.BodyStructureSinglePartExt, error) {
	var ext imap.BodyStructureSinglePartExt

	var md5 string
	if !dec.ExpectNString(&md5) {
		return nil, dec.Err()
	}

	if !dec.SP() {
		return &ext, nil
	}

	var err error
	ext.Disposition, err = readBodyFldDsp(dec, options)
	if err != nil {
		return nil, fmt.Errorf("in body-fld-dsp: %w", err)
	}

	if !dec.SP() {
		return &ext, nil
	}

	ext.Language, err = readBodyFldLang(dec)
	if err != nil {
		return nil, fmt.Errorf("in body-fld-lang: %w", err)
	}

	if !dec.SP() {
		return &ext, nil
	}

	if !dec.ExpectNString(&ext.Location) {
		return nil, dec.Err()
	}

	return &ext, nil
}

// readChildlessBodyTypeMpart reads the malformed multipart described in
// readBody: no child bodies, the media subtype already consumed, and optional
// body-ext-mpart left to read.
func readChildlessBodyTypeMpart(dec *imapwire.Decoder, subtype string, hasSP bool, options *Options) (*imap.BodyStructureMultiPart, error) {
	bs := imap.BodyStructureMultiPart{Subtype: subtype}
	if !hasSP {
		// Nothing follows the subtype at all, e.g. ("ALTERNATIVE").
		return &bs, nil
	}

	var err error
	bs.Extended, err = readBodyExtMpart(dec, options)
	if err != nil {
		return nil, fmt.Errorf("in body-ext-mpart: %w", err)
	}
	return &bs, nil
}

func readBodyTypeMpart(dec *imapwire.Decoder, options *Options, depth int) (*imap.BodyStructureMultiPart, error) {
	var bs imap.BodyStructureMultiPart

	for {
		child, err := readBodyDepth(dec, options, depth+1)
		if err != nil {
			return nil, err
		}
		bs.Children = append(bs.Children, child)

		if dec.SP() && dec.String(&bs.Subtype) {
			break
		}
	}

	if dec.SP() {
		var err error
		bs.Extended, err = readBodyExtMpart(dec, options)
		if err != nil {
			return nil, fmt.Errorf("in body-ext-mpart: %w", err)
		}
	}

	return &bs, nil
}

func readBodyExtMpart(dec *imapwire.Decoder, options *Options) (*imap.BodyStructureMultiPartExt, error) {
	var ext imap.BodyStructureMultiPartExt

	var err error
	ext.Params, err = readBodyFldParam(dec, options)
	if err != nil {
		return nil, fmt.Errorf("in body-fld-param: %w", err)
	}

	if !dec.SP() {
		return &ext, nil
	}

	ext.Disposition, err = readBodyFldDsp(dec, options)
	if err != nil {
		return nil, fmt.Errorf("in body-fld-dsp: %w", err)
	}

	if !dec.SP() {
		return &ext, nil
	}

	ext.Language, err = readBodyFldLang(dec)
	if err != nil {
		return nil, fmt.Errorf("in body-fld-lang: %w", err)
	}

	if !dec.SP() {
		return &ext, nil
	}

	if !dec.ExpectNString(&ext.Location) {
		return nil, dec.Err()
	}

	return &ext, nil
}

func readBodyFldDsp(dec *imapwire.Decoder, options *Options) (*imap.BodyStructureDisposition, error) {
	if !dec.Special('(') {
		if !dec.ExpectNIL() {
			return nil, dec.Err()
		}
		return nil, nil
	}

	var disp imap.BodyStructureDisposition
	if !dec.ExpectString(&disp.Value) || !dec.ExpectSP() {
		return nil, dec.Err()
	}

	var err error
	disp.Params, err = readBodyFldParam(dec, options)
	if err != nil {
		return nil, err
	}
	if !dec.ExpectSpecial(')') {
		return nil, dec.Err()
	}
	return &disp, nil
}

func readBodyFldParam(dec *imapwire.Decoder, options *Options) (map[string]string, error) {
	var (
		params map[string]string
		k      string
	)
	err := dec.ExpectNList(func() error {
		var s string
		if k != "" && dec.Atom(&s) {
			// mail.ru can send ("boundary" NIL). Drop just that pair so
			// the rest of the FETCH survives. A quoted "" is still a value.
			// See emersion/go-imap#803.
			if !dec.Expect(imapwire.EqualFoldASCII(s, "NIL"), "parameter value") {
				return dec.Err()
			}
			k = ""
			return nil
		}
		if !dec.ExpectStringAllowStrayQuotes(&s) {
			return dec.Err()
		}

		if k == "" {
			k = s
		} else {
			if params == nil {
				params = make(map[string]string)
			}
			decoded, _ := options.decodeText(s)
			// TODO: handle error

			params[imapwire.ToLowerASCII(k)] = decoded
			k = ""
		}

		return nil
	})
	if err != nil {
		return nil, err
	} else if k != "" {
		return nil, fmt.Errorf("in body-fld-param: key without value")
	}
	return params, nil
}

func readBodyFldLang(dec *imapwire.Decoder) ([]string, error) {
	var l []string
	isList, err := dec.List(func() error {
		var s string
		if !dec.ExpectString(&s) {
			return dec.Err()
		}
		l = append(l, s)
		return nil
	})
	if err != nil || isList {
		return l, err
	}

	var s string
	if !dec.ExpectNString(&s) {
		return nil, dec.Err()
	}
	if s != "" {
		return []string{s}, nil
	} else {
		return nil, nil
	}
}

func readSectionSpec(dec *imapwire.Decoder) (*imap.FetchItemBodySection, error) {
	var section imap.FetchItemBodySection

	var (
		dot bool
		err error
	)
	section.Part, dot, err = readSectionPart(dec)
	if err != nil {
		return nil, err
	}
	if dot || len(section.Part) == 0 {
		var specifier string
		if dot {
			if !dec.ExpectAtom(&specifier) {
				return nil, dec.Err()
			}
		} else {
			dec.Atom(&specifier)
		}
		specifier = imapwire.ToUpperASCII(specifier)
		section.Specifier = imap.PartSpecifier(specifier)

		if specifier == "HEADER.FIELDS" || specifier == "HEADER.FIELDS.NOT" {
			if !dec.ExpectSP() {
				return nil, dec.Err()
			}
			var err error
			headerList, err := readHeaderList(dec)
			if err != nil {
				return nil, err
			}
			section.Specifier = imap.PartSpecifierHeader
			if specifier == "HEADER.FIELDS" {
				section.HeaderFields = headerList
			} else {
				section.HeaderFieldsNot = headerList
			}
		}
	}

	if !dec.ExpectSpecial(']') {
		return nil, dec.Err()
	}

	offset, err := readPartialOffset(dec)
	if err != nil {
		return nil, err
	}
	if offset != nil {
		section.Partial = &imap.SectionPartial{Offset: *offset}
	}

	return &section, nil
}

// readPartialOffset reads the origin octet a server echoes after a partial
// section. The request's offset is a number64 (RFC 9051 §9, partial), so a
// server answering one at or above 2^32 has to echo more than 32 bits.
func readPartialOffset(dec *imapwire.Decoder) (*int64, error) {
	if !dec.Special('<') {
		return nil, nil
	}
	var offset int64
	if !dec.ExpectNumber64(&offset) || !dec.ExpectSpecial('>') {
		return nil, dec.Err()
	}
	return &offset, nil
}

func readHeaderList(dec *imapwire.Decoder) ([]string, error) {
	var l []string
	err := dec.ExpectList(func() error {
		var s string
		if !dec.ExpectAString(&s) {
			return dec.Err()
		}
		l = append(l, s)
		return nil
	})
	return l, err
}

// readSectionPart reads section-part, nz-number *("." nz-number), if there is
// one. dot reports a dot after it not followed by a number, which comes before
// a section-text such as HEADER.
func readSectionPart(dec *imapwire.Decoder) (part []int, dot bool, err error) {
	for {
		dot = len(part) > 0
		if dot && !dec.Special('.') {
			return part, false, nil
		}

		// A digit starts a number, which must then fit: Number would take
		// one too large for no number at all, and the section for another.
		if !dec.NextByteIsDigit() {
			return part, dot, dec.Err()
		}
		var num uint32
		if !dec.ExpectNumber(&num) {
			return nil, false, dec.Err()
		}
		if num == 0 {
			return nil, false, fmt.Errorf("in section-part: part numbers start at 1, got 0")
		}
		// A 32-bit target's int would turn it negative.
		if uint64(num) > math.MaxInt {
			return nil, false, fmt.Errorf("in section-part: part number %v is too large", num)
		}
		part = append(part, int(num))
	}
}

type fetchLiteralReader struct {
	imap.LiteralReader
	ch  chan<- struct{}
	msg *FetchMessageData
}

func (lit *fetchLiteralReader) Read(b []byte) (int, error) {
	lit.msg.mu.Lock()
	defer lit.msg.mu.Unlock()
	if lit.msg.released {
		return 0, errFetchMessageReleased
	}
	return lit.read(b)
}

// read is Read with lit.msg.mu held.
func (lit *fetchLiteralReader) read(b []byte) (int, error) {
	n, err := lit.LiteralReader.Read(b)
	if err != nil && lit.ch != nil {
		close(lit.ch)
		lit.ch = nil
	}
	return n, err
}

// drain reads the literal to its end with lit.msg.mu held.
func (lit *fetchLiteralReader) drain() {
	var buf [4096]byte
	for {
		if _, err := lit.read(buf[:]); err != nil {
			return
		}
	}
}
