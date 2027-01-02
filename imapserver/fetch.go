package imapserver

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"math"
	"mime"
	"sort"
	"strings"
	"time"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/internal"
	"github.com/migadu/go-imap/internal/imapwire"
)

const envelopeDateLayout = "Mon, 02 Jan 2006 15:04:05 -0700"

// envelopeDate formats an envelope date with its explicit source-zone status.
func envelopeDate(t time.Time, unknownZone bool) string {
	if unknownZone {
		return t.UTC().Format("Mon, 02 Jan 2006 15:04:05") + " -0000"
	}
	return t.Format(envelopeDateLayout)
}

type fetchWriterOptions struct {
	bodyStructure struct {
		extended    bool // BODYSTRUCTURE
		nonExtended bool // BODY
	}
	obsolete map[*imap.FetchItemBodySection]string
	preview  struct {
		requested bool // PREVIEW
		lazy      bool // PREVIEW (LAZY)
	}
}

func (c *Conn) handleFetch(dec *imapwire.Decoder, numKind NumKind) error {
	var numSet imap.NumSet
	if !dec.ExpectSP() || !dec.ExpectNumSet(numKind.wire(), &numSet) || !dec.ExpectSP() {
		return dec.Err()
	}

	var options imap.FetchOptions
	writerOptions := fetchWriterOptions{obsolete: make(map[*imap.FetchItemBodySection]string)}
	// fetch-att / "(" fetch-att *(SP fetch-att) ")" (RFC 9051 §9)
	isList, err := dec.NonEmptyList(func() error {
		name, err := readFetchAttName(dec)
		if err != nil {
			return err
		}
		switch name {
		case "ALL", "FAST", "FULL":
			return newClientBugError("FETCH macros are not allowed in a list")
		}
		return handleFetchAtt(c, dec, name, &options, &writerOptions)
	})
	if err != nil {
		return err
	}
	if !isList {
		name, err := readFetchAttName(dec)
		if err != nil {
			return err
		}

		// Handle macros
		switch name {
		case "ALL":
			options.Flags = true
			options.InternalDate = true
			options.RFC822Size = true
			options.Envelope = true
		case "FAST":
			options.Flags = true
			options.InternalDate = true
			options.RFC822Size = true
		case "FULL":
			options.Flags = true
			options.InternalDate = true
			options.RFC822Size = true
			options.Envelope = true
			handleFetchBodyStructure(&options, &writerOptions, false)
		default:
			if err := handleFetchAtt(c, dec, name, &options, &writerOptions); err != nil {
				return err
			}
		}
	}

	// Parse FETCH modifiers.
	//
	// Per RFC 4466 §2.2 and RFC 7162 §6, both CHANGEDSINCE and VANISHED are
	// fetch-modifier items; the canonical form is a parenthesised group:
	//   (CHANGEDSINCE n)            — CHANGEDSINCE only
	//   (CHANGEDSINCE n VANISHED)   — both modifiers (RFC-correct)
	//
	// For broad compatibility the parser also accepts:
	//   (CHANGEDSINCE n) VANISHED   — non-standard hybrid (old library versions)
	//   CHANGEDSINCE n [VANISHED]   — bare/unparenthesised (non-standard)
	if dec.SP() {
		if dec.Special('(') {
			// Parenthesised modifier list.
			for {
				var param string
				if !dec.ExpectAtom(&param) {
					return dec.Err()
				}
				switch imapwire.ToUpperASCII(param) {
				case "CHANGEDSINCE":
					if err := handleChangedSince(c, dec, &options); err != nil {
						return err
					}
				case "VANISHED":
					if numKind != NumKindUID {
						return newClientBugError("VANISHED modifier only allowed with UID FETCH")
					}
					options.Vanished = true
				default:
					return newClientBugError(fmt.Sprintf("Unknown FETCH modifier: %v", param))
				}
				if !dec.SP() {
					break
				}
			}
			if !dec.ExpectSpecial(')') {
				return dec.Err()
			}
			// After the closing ), accept a trailing bare VANISHED to handle
			// the non-standard "(CHANGEDSINCE n) VANISHED" hybrid emitted by
			// older versions of this library.
			if dec.SP() {
				// The space commits the client to a modifier, so a failure here is
				// the command's failure: swallowing it used to let the parse run on
				// with an error already recorded, and the decoder now stops reading
				// input at that point, so what followed failed further from the cause.
				var atom string
				if !dec.ExpectAtom(&atom) {
					return dec.Err()
				}
				if imapwire.ToUpperASCII(atom) != "VANISHED" {
					return newClientBugError(fmt.Sprintf("Unexpected FETCH modifier: %v", atom))
				}
				if numKind != NumKindUID {
					return newClientBugError("VANISHED modifier only allowed with UID FETCH")
				}
				options.Vanished = true
			}
		} else {
			// Bare uid-fetch-modifier items (RFC 7162 §6):
			//   CHANGEDSINCE n [VANISHED]
			for {
				var modifier string
				if !dec.Atom(&modifier) {
					break
				}
				switch imapwire.ToUpperASCII(modifier) {
				case "CHANGEDSINCE":
					if err := handleChangedSince(c, dec, &options); err != nil {
						return err
					}
				case "VANISHED":
					if numKind != NumKindUID {
						return newClientBugError("VANISHED modifier only allowed with UID FETCH")
					}
					options.Vanished = true
				default:
					return newClientBugError(fmt.Sprintf("Unknown FETCH modifier: %v", modifier))
				}
				if !dec.SP() {
					break
				}
			}
		}
	}

	// RFC 7162 §3.2.6: VANISHED MUST only be used together with CHANGEDSINCE.
	if options.Vanished && options.ChangedSince == 0 {
		return newClientBugError("VANISHED modifier requires CHANGEDSINCE modifier (RFC 7162 §3.2.6)")
	}

	if !dec.ExpectCRLF() {
		return dec.Err()
	}

	if err := c.checkState(imap.ConnStateSelected); err != nil {
		return err
	}
	c.commitCondStore()

	// FETCH must not implicitly set \Seen on a read-only selection. The
	// obsolete RFC822 forms are already represented as body sections.
	// A READ-ONLY SELECT with private flags leaves the decision to the
	// backend, as STORE does: the "s" right covers setting \Seen during
	// FETCH BODY[...] (RFC 4314 §4).
	if c.selectedReadOnly && !c.selectedPrivateStore {
		for _, bs := range options.BodySection {
			bs.Peek = true
		}
		for _, bs := range options.BinarySection {
			bs.Peek = true
		}
	}

	if numKind == NumKindUID {
		options.UID = true

		if err := c.announceMessages(); err != nil {
			return err
		}
	}

	w := &FetchWriter{conn: c, options: writerOptions}
	if err := c.session.Fetch(c.ctx, w, numSet, &options); err != nil {
		return err
	}
	return nil
}

// handleChangedSince reads the value of a CHANGEDSINCE fetch modifier whose
// name has been consumed. The modifier is CONDSTORE's (RFC 7162 §3.1.4.1),
// and "any modifiers not defined by extensions that the server supports must
// be rejected with a BAD response" (RFC 4466 §2.4): ignoring it would return
// every message the client asked to leave out. Its value is a
// mod-sequence-value (RFC 7162 §7), never 0, so ChangedSince == 0 still means
// the modifier is absent.
func handleChangedSince(c *Conn, dec *imapwire.Decoder, options *imap.FetchOptions) error {
	if !dec.ExpectSP() || !dec.ExpectModSequenceValue(&options.ChangedSince) {
		return dec.Err()
	}
	if !c.supportsCondStore() {
		return newClientBugError("CHANGEDSINCE requires CONDSTORE")
	}
	// CHANGEDSINCE implicitly adds the MODSEQ data item (RFC 7162 §3.1.4.1)
	// and is a CONDSTORE-enabling modifier (RFC 7162 §3.1).
	options.ModSeq = true
	c.markCondStoreEnabled()
	return nil
}

func handleFetchAtt(c *Conn, dec *imapwire.Decoder, attName string, options *imap.FetchOptions, writerOptions *fetchWriterOptions) error {
	switch attName {
	case "BODYSTRUCTURE":
		handleFetchBodyStructure(options, writerOptions, true)
	case "ENVELOPE":
		options.Envelope = true
	case "FLAGS":
		options.Flags = true
	case "INTERNALDATE":
		options.InternalDate = true
	case "RFC822.SIZE":
		options.RFC822Size = true
	case "UID":
		options.UID = true
	case "MODSEQ":
		// MODSEQ is CONDSTORE's (RFC 7162 §3.1.4.2). Dropping it instead
		// would leave a lone MODSEQ with nothing to answer, and msg-att needs
		// at least one item (RFC 9051 §9).
		if !c.supportsCondStore() {
			return newClientBugError("MODSEQ requires CONDSTORE")
		}
		options.ModSeq = true
		// Requesting the MODSEQ data item is a CONDSTORE-enabling command
		// (RFC 7162 §3.1).
		c.markCondStoreEnabled()
	case "PREVIEW":
		if !c.supportsPreview() {
			return newClientBugError("Unknown FETCH data item")
		}
		return handleFetchPreview(dec, options, writerOptions)
	case "RFC822": // equivalent to BODY[]
		bs := &imap.FetchItemBodySection{}
		writerOptions.obsolete[bs] = attName
		options.BodySection = append(options.BodySection, bs)
	case "RFC822.PEEK": // obsolete, equivalent to BODY.PEEK[], used by Outlook
		bs := &imap.FetchItemBodySection{Peek: true}
		// PEEK only modifies the request: the response item is RFC822
		// (RFC 1730 §9).
		writerOptions.obsolete[bs] = "RFC822"
		options.BodySection = append(options.BodySection, bs)
	case "RFC822.HEADER": // equivalent to BODY.PEEK[HEADER]
		bs := &imap.FetchItemBodySection{
			Specifier: imap.PartSpecifierHeader,
			Peek:      true,
		}
		writerOptions.obsolete[bs] = attName
		options.BodySection = append(options.BodySection, bs)
	case "RFC822.TEXT": // equivalent to BODY[TEXT]
		bs := &imap.FetchItemBodySection{
			Specifier: imap.PartSpecifierText,
		}
		writerOptions.obsolete[bs] = attName
		options.BodySection = append(options.BodySection, bs)
	case "BINARY", "BINARY.PEEK":
		part, err := readSectionBinary(dec)
		if err != nil {
			return err
		}
		partial, err := maybeReadPartial(dec)
		if err != nil {
			return err
		}
		bs := &imap.FetchItemBinarySection{
			Part:    part,
			Partial: partial,
			Peek:    attName == "BINARY.PEEK",
		}
		options.BinarySection = append(options.BinarySection, bs)
	case "BINARY.SIZE":
		part, err := readSectionBinary(dec)
		if err != nil {
			return err
		}
		bss := &imap.FetchItemBinarySectionSize{Part: part}
		options.BinarySectionSize = append(options.BinarySectionSize, bss)
	case "BODY":
		if !dec.Special('[') {
			handleFetchBodyStructure(options, writerOptions, false)
			return nil
		}
		section := imap.FetchItemBodySection{}
		err := readSection(dec, &section)
		if err != nil {
			return err
		}
		section.Partial, err = maybeReadPartial(dec)
		if err != nil {
			return err
		}
		options.BodySection = append(options.BodySection, &section)
	case "BODY.PEEK":
		if !dec.ExpectSpecial('[') {
			return dec.Err()
		}
		section := imap.FetchItemBodySection{Peek: true}
		err := readSection(dec, &section)
		if err != nil {
			return err
		}
		section.Partial, err = maybeReadPartial(dec)
		if err != nil {
			return err
		}
		options.BodySection = append(options.BodySection, &section)
	default:
		return newClientBugError("Unknown FETCH data item")
	}
	return nil
}

func handleFetchBodyStructure(options *imap.FetchOptions, writerOptions *fetchWriterOptions, extended bool) {
	if options.BodyStructure == nil || extended {
		options.BodyStructure = &imap.FetchItemBodyStructure{Extended: extended}
	}
	if extended {
		writerOptions.bodyStructure.extended = true
	} else {
		writerOptions.bodyStructure.nonExtended = true
	}
}

// handleFetchPreview reads the optional modifiers of a PREVIEW data item
// (RFC 8970 §6):
//
//	fetch-att =/ "PREVIEW" [SP "(" preview-mod *(SP preview-mod) ")"]
//	preview-mod = "LAZY"
//
// A parenthesis after PREVIEW is not necessarily its own: in the bare form
// "FETCH 1 PREVIEW (CHANGEDSINCE 5)" it opens the command's fetch-modifiers.
// LAZY is the only preview-mod and no fetch-modifier starts with it, so the
// list is PREVIEW's when it starts with LAZY, and anything else is left to the
// caller.
func handleFetchPreview(dec *imapwire.Decoder, options *imap.FetchOptions, writerOptions *fetchWriterOptions) error {
	lazy := false
	if dec.NextBytesFold(" (LAZY") {
		if !dec.ExpectSP() || !dec.ExpectSpecial('(') {
			return dec.Err()
		}
		for {
			var mod string
			if !dec.ExpectAtom(&mod) {
				return dec.Err()
			}
			if imapwire.ToUpperASCII(mod) != "LAZY" {
				return newClientBugError("Unknown PREVIEW modifier")
			}
			lazy = true
			if dec.Special(')') {
				break
			}
			if !dec.ExpectSP() {
				return dec.Err()
			}
		}
	}
	if err := dec.Err(); err != nil {
		return err
	}

	// One response item answers every PREVIEW in the command, so NIL is only
	// allowed if all of them were LAZY.
	if options.Preview != nil {
		lazy = lazy && options.Preview.Lazy
	}
	options.Preview = &imap.FetchItemPreview{Lazy: lazy}
	writerOptions.preview.requested = true
	writerOptions.preview.lazy = lazy
	return nil
}

func readFetchAttName(dec *imapwire.Decoder) (string, error) {
	var attName string
	if !dec.Expect(dec.Func(&attName, isMsgAttNameChar), "msg-att name") {
		return "", dec.Err()
	}
	return imapwire.ToUpperASCII(attName), nil
}

func isMsgAttNameChar(ch byte) bool {
	return ch != '[' && imapwire.IsAtomChar(ch)
}

func readSection(dec *imapwire.Decoder, section *imap.FetchItemBodySection) error {
	if dec.Special(']') {
		return nil
	}

	var (
		dot bool
		err error
	)
	section.Part, dot, err = readSectionPart(dec)
	if err != nil {
		return err
	}
	if dot || len(section.Part) == 0 {
		var specifier string
		if dot {
			if !dec.ExpectAtom(&specifier) {
				return dec.Err()
			}
		} else {
			dec.Atom(&specifier)
		}

		switch specifier := imap.PartSpecifier(imapwire.ToUpperASCII(specifier)); specifier {
		case imap.PartSpecifierNone, imap.PartSpecifierHeader, imap.PartSpecifierMIME, imap.PartSpecifierText:
			section.Specifier = specifier
		case "HEADER.FIELDS", "HEADER.FIELDS.NOT":
			if !dec.ExpectSP() {
				return dec.Err()
			}
			var err error
			headerList, err := readHeaderList(dec)
			if err != nil {
				return err
			}
			section.Specifier = imap.PartSpecifierHeader
			if specifier == "HEADER.FIELDS" {
				section.HeaderFields = headerList
			} else {
				section.HeaderFieldsNot = headerList
			}
		default:
			return newClientBugError("unknown body section specifier")
		}
	}

	if !dec.ExpectSpecial(']') {
		return dec.Err()
	}

	return nil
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
		// one too large for no number at all.
		if !dec.NextByteIsDigit() {
			return part, dot, dec.Err()
		}
		var num uint32
		if !dec.ExpectNumber(&num) {
			return nil, false, dec.Err()
		}
		if num == 0 {
			return nil, false, newClientBugError("Section part numbers start at 1")
		}
		// A 32-bit target's int would turn it negative.
		if uint64(num) > math.MaxInt {
			return nil, false, newClientBugError("Section part number too large")
		}
		part = append(part, int(num))
	}
}

// readHeaderList reads header-list = "(" header-fld-name *(SP
// header-fld-name) ")" (RFC 9051 §9).
func readHeaderList(dec *imapwire.Decoder) ([]string, error) {
	var l []string
	err := dec.ExpectNonEmptyList(func() error {
		var s string
		if !dec.ExpectAString(&s) {
			return dec.Err()
		}
		l = append(l, s)
		return nil
	})
	return l, err
}

func readSectionBinary(dec *imapwire.Decoder) ([]int, error) {
	if !dec.ExpectSpecial('[') {
		return nil, dec.Err()
	}
	if dec.Special(']') {
		return nil, nil
	}

	var l []int
	for {
		var num uint32
		if !dec.ExpectNumber(&num) {
			return l, dec.Err()
		}
		if num == 0 {
			return l, newClientBugError("Section part numbers start at 1")
		}
		if uint64(num) > math.MaxInt {
			return l, newClientBugError("Section part number too large")
		}
		l = append(l, int(num))

		if !dec.Special('.') {
			break
		}
	}

	if !dec.ExpectSpecial(']') {
		return l, dec.Err()
	}
	return l, nil
}

func maybeReadPartial(dec *imapwire.Decoder) (*imap.SectionPartial, error) {
	if !dec.Special('<') {
		return nil, nil
	}
	var partial imap.SectionPartial
	if !dec.ExpectNumber64(&partial.Offset) || !dec.ExpectSpecial('.') || !dec.ExpectNumber64(&partial.Size) || !dec.ExpectSpecial('>') {
		return nil, dec.Err()
	}
	return &partial, nil
}

// FetchWriter writes FETCH responses.
type FetchWriter struct {
	conn    *Conn
	options fetchWriterOptions
}

// WriteVanished writes a VANISHED response for QRESYNC FETCH operations.
//
// This should be called when handling UID FETCH with the VANISHED modifier
// (RFC 7162 §3.2.6). The earlier parameter should be true when used with
// CHANGEDSINCE to indicate historical data.
//
// Server implementations should call this before writing any FETCH message
// responses to provide the list of expunged UIDs.
func (w *FetchWriter) WriteVanished(uids imap.UIDSet, earlier bool) error {
	return w.conn.writeVanished(uids, earlier)
}

// WriteMailboxFlags writes a FLAGS response listing the flags of the selected
// mailbox (RFC 9051 §7.3.5).
//
// A STORE (or FETCH) that gives a message a keyword the client has not been
// told the mailbox uses calls this before the FETCH responses showing it, so a
// client that tracks the mailbox's keywords from FLAGS learns of it before it
// is used. The list replaces the client's, so it must contain every flag
// announced before. A backend that queues the update instead
// (MailboxTracker.QueueMailboxFlags) has it written only after the command's
// own FETCH responses.
func (w *FetchWriter) WriteMailboxFlags(flags []imap.Flag) error {
	return w.conn.writeFlags(flags)
}

// CreateMessage writes a FETCH response for a message.
//
// seqNum is the message's sequence number as the client sees it, and must not
// be zero. SessionTracker.EncodeSeqNum returns zero for a message the client
// has not been told about; leave such a message out, as if it had arrived after
// the command. New messages are announced before Session.Fetch is called for
// UID FETCH, so this only concerns messages which arrive while the command
// runs, or which NOTIFY (RFC 5465) keeps from being announced.
//
// FetchResponseWriter.Close must be called.
func (cmd *FetchWriter) CreateMessage(seqNum uint32) *FetchResponseWriter {
	enc := newResponseEncoder(cmd.conn)
	enc.Atom("*").SP().Number(seqNum).SP().Atom("FETCH").SP().Special('(')
	return &FetchResponseWriter{enc: enc, options: cmd.options}
}

// FetchResponseWriter writes a single FETCH response for a message.
type FetchResponseWriter struct {
	enc     *responseEncoder
	options fetchWriterOptions

	hasItem bool
}

func (w *FetchResponseWriter) writeItemSep() {
	if w.hasItem {
		w.enc.SP()
	}
	w.hasItem = true
}

// WriteUID writes the message's UID.
func (w *FetchResponseWriter) WriteUID(uid imap.UID) {
	w.writeItemSep()
	w.enc.Atom("UID").SP().UID(uid)
}

// WriteFlags writes the message's flags.
func (w *FetchResponseWriter) WriteFlags(flags []imap.Flag) {
	w.writeItemSep()
	// Flags can be queued before ENABLE IMAP4rev2. Check the revision under
	// the encoder lock so queued \Recent flags cannot follow ENABLED.
	rev2 := w.enc.conn.isIMAP4rev2()
	list := w.enc.Atom("FLAGS").SP().BeginList()
	for _, flag := range flags {
		if rev2 && imapwire.EqualFoldASCII(string(flag), string(internal.FlagRecent)) {
			continue
		}
		list.Item().Flag(flag)
	}
	list.End()
}

// WriteRFC822Size writes the message's full size.
func (w *FetchResponseWriter) WriteRFC822Size(size int64) {
	w.writeItemSep()
	w.enc.Atom("RFC822.SIZE").SP().Number64(size)
}

// WriteInternalDate writes the message's internal date.
func (w *FetchResponseWriter) WriteInternalDate(t time.Time) {
	w.writeItemSep()
	w.enc.Atom("INTERNALDATE").SP().String(t.Format(internal.DateTimeLayout))
}

// WriteBodySection writes a body section.
//
// The returned io.WriteCloser must be closed before writing any more message
// data items.
func (w *FetchResponseWriter) WriteBodySection(section *imap.FetchItemBodySection, size int64) io.WriteCloser {
	w.writeItemSep()
	enc := w.enc.Encoder

	if obs, ok := w.options.obsolete[section]; ok {
		enc.Atom(obs)
	} else {
		writeItemBodySection(enc, section)
	}

	enc.SP()
	return w.enc.Literal(size)
}

func writeItemBodySection(enc *imapwire.Encoder, section *imap.FetchItemBodySection) {
	enc.Atom("BODY")
	enc.Special('[')
	writeSectionPart(enc, section.Part)
	if len(section.Part) > 0 && section.Specifier != imap.PartSpecifierNone {
		enc.Special('.')
	}
	if section.Specifier != imap.PartSpecifierNone {
		enc.Atom(string(section.Specifier))

		var headerList []string
		if len(section.HeaderFields) > 0 {
			headerList = section.HeaderFields
			enc.Atom(".FIELDS")
		} else if len(section.HeaderFieldsNot) > 0 {
			headerList = section.HeaderFieldsNot
			enc.Atom(".FIELDS.NOT")
		}

		if len(headerList) > 0 {
			enc.SP().List(len(headerList), func(i int) {
				enc.String(headerList[i])
			})
		}
	}
	enc.Special(']')
	// The request carries a number64 offset (RFC 9051 §9, partial), so echo
	// it whole: the client matches the response to its request by this
	// number, and the low 32 bits of a larger offset name the wrong origin.
	if partial := section.Partial; partial != nil {
		enc.Special('<').Number64(partial.Offset).Special('>')
	}
}

// WriteBinarySection writes a binary section as a literal8.
//
// The returned io.WriteCloser must be closed before writing any more message
// data items.
//
// A caller that holds the decoded section should use WriteBinarySectionBytes,
// which sends a literal8 only when the section needs one.
func (w *FetchResponseWriter) WriteBinarySection(section *imap.FetchItemBinarySection, size int64) io.WriteCloser {
	return w.writeBinarySection(section, size, true)
}

// WriteBinarySectionBytes writes a binary section from its decoded octets, as
// a literal8 if they contain a NUL octet and as a literal otherwise.
//
// RFC 9051 §7.5.2: "If the domain of the decoded data is "8bit" and the data
// does not contain the NUL octet, the server SHOULD return the data in a
// <string> instead of a <literal8>; this allows the client to determine if
// the "8bit" data contains the NUL octet without having to explicitly scan
// the data stream for NULs." A literal carries any octet but NUL (CHAR8 =
// %x01-ff), so only NUL needs the literal8.
func (w *FetchResponseWriter) WriteBinarySectionBytes(section *imap.FetchItemBinarySection, b []byte) error {
	wc := w.writeBinarySection(section, int64(len(b)), bytes.IndexByte(b, 0) >= 0)
	_, writeErr := wc.Write(b)
	closeErr := wc.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func (w *FetchResponseWriter) writeBinarySection(section *imap.FetchItemBinarySection, size int64, literal8 bool) io.WriteCloser {
	w.writeItemSep()
	enc := w.enc.Encoder

	enc.Atom("BINARY").Special('[')
	writeSectionPart(enc, section.Part)
	enc.Special(']')
	// RFC 3516 §4.2 gives a partial BINARY the semantics of a partial BODY,
	// so echo the origin octet the same way, e.g. BINARY[]<0> ~{n}.
	if partial := section.Partial; partial != nil {
		enc.Special('<').Number64(partial.Offset).Special('>')
	}
	enc.SP()
	if literal8 {
		enc.Special('~')
	}
	return w.enc.Literal(size)
}

// WriteBinarySectionSize writes a binary section size.
func (w *FetchResponseWriter) WriteBinarySectionSize(section *imap.FetchItemBinarySectionSize, size uint32) {
	w.writeItemSep()
	enc := w.enc.Encoder

	enc.Atom("BINARY.SIZE").Special('[')
	writeSectionPart(enc, section.Part)
	enc.Special(']').SP().Number(size)
}

// WriteEnvelope writes the message's envelope.
func (w *FetchResponseWriter) WriteEnvelope(envelope *imap.Envelope) {
	w.writeItemSep()
	enc := w.enc.Encoder
	enc.Atom("ENVELOPE").SP()
	writeEnvelope(enc, envelope)
}

// WriteModSeq writes the message's MODSEQ.
//
// The item is silently dropped unless the client is CONDSTORE-aware
// (RFC 7162 §3.1.2): strict parsers such as mbsync/isync treat a FETCH
// response carrying an unrequested MODSEQ as malformed. Backends may therefore
// call WriteModSeq unconditionally; the gate mirrors the one for unsolicited
// flag updates in UpdateWriter.WriteMessageFlags. A legitimately solicited
// MODSEQ (FETCH MODSEQ/CHANGEDSINCE, conditional STORE) is never suppressed:
// those commands are themselves CONDSTORE-enabling, so the client is aware by
// the time the response is written. supportsCondStore is also required so a
// capability filter can suppress the item mid-connection.
func (w *FetchResponseWriter) WriteModSeq(modSeq uint64) {
	conn := w.enc.conn
	if conn != nil {
		if !(conn.supportsCondStore() && conn.CondStoreEnabled()) {
			return
		}
	}
	w.writeItemSep()
	w.enc.Atom("MODSEQ").SP().Special('(').ModSeq(modSeq).Special(')')
	if conn != nil {
		conn.noteFetchModSeq(modSeq)
	}
}

// WritePreview writes the message's PREVIEW (RFC 8970).
//
// Pass available=false when no preview could be produced without undue delay.
// That is answered NIL only if the client asked for PREVIEW (LAZY); otherwise
// it is the empty string, because a server MUST NOT return NIL to a request
// made without LAZY. An empty text means the message has no preview, and
// clients will not ask again.
//
// The item is dropped unless the command requested it, so backends may call
// WritePreview unconditionally. The text is made safe for the wire: invalid
// UTF-8 and control characters are removed and it is cut to 256 characters.
func (w *FetchResponseWriter) WritePreview(text string, available bool) {
	if !w.options.preview.requested {
		return
	}
	w.writeItemSep()
	w.enc.Atom("PREVIEW").SP()
	if !available {
		if w.options.preview.lazy {
			w.enc.NIL()
		} else {
			w.enc.Quoted("")
		}
		return
	}
	w.enc.String(internal.SanitizePreview(text))
}

// WriteBodyStructure writes the message's body structure (either BODYSTRUCTURE
// or BODY).
func (w *FetchResponseWriter) WriteBodyStructure(bs imap.BodyStructure) {
	if w.options.bodyStructure.nonExtended {
		w.writeBodyStructure(bs, false)
	}

	if w.options.bodyStructure.extended {
		var isExtended bool
		switch bs := bs.(type) {
		case *imap.BodyStructureSinglePart:
			isExtended = bs.Extended != nil
		case *imap.BodyStructureMultiPart:
			isExtended = bs.Extended != nil
		}
		if !isExtended {
			panic("imapserver: client requested extended body structure but a non-extended one is written back")
		}

		w.writeBodyStructure(bs, true)
	}
}

func (w *FetchResponseWriter) writeBodyStructure(bs imap.BodyStructure, extended bool) {
	item := "BODY"
	if extended {
		item = "BODYSTRUCTURE"
	}

	w.writeItemSep()
	enc := w.enc.Encoder
	enc.Atom(item).SP()
	writeBodyStructure(enc, bs, extended)
}

// Close closes the FETCH message writer.
func (w *FetchResponseWriter) Close() error {
	if w.enc == nil {
		return fmt.Errorf("imapserver: FetchResponseWriter already closed")
	}
	err := w.enc.Special(')').CRLF()
	w.enc.end()
	w.enc = nil
	return err
}

func writeEnvelope(enc *imapwire.Encoder, envelope *imap.Envelope) {
	if envelope == nil {
		envelope = new(imap.Envelope)
	}

	sender := envelope.Sender
	if sender == nil {
		sender = envelope.From
	}
	replyTo := envelope.ReplyTo
	if replyTo == nil {
		replyTo = envelope.From
	}

	enc.Special('(')
	if envelope.Date.IsZero() {
		enc.NIL()
	} else {
		enc.String(envelopeDate(envelope.Date, envelope.DateUnknownZone))
	}
	enc.SP()
	writeNString(enc, mime.QEncoding.Encode("utf-8", envelope.Subject))
	addrs := [][]imap.Address{
		envelope.From,
		sender,
		replyTo,
		envelope.To,
		envelope.Cc,
		envelope.Bcc,
	}
	for _, l := range addrs {
		enc.SP()
		writeAddressList(enc, l)
	}
	enc.SP()
	if len(envelope.InReplyTo) > 0 {
		enc.String("<" + strings.Join(envelope.InReplyTo, "> <") + ">")
	} else {
		enc.NIL()
	}
	enc.SP()
	if envelope.MessageID != "" {
		enc.String("<" + envelope.MessageID + ">")
	} else {
		enc.NIL()
	}
	enc.Special(')')
}

func writeAddressList(enc *imapwire.Encoder, l []imap.Address) {
	if len(l) == 0 {
		enc.NIL()
		return
	}

	// env-from etc. are "(" 1*address ")": no SP between the addresses (RFC 3501
	// and RFC 9051 §9), unlike enc.List's "(" x *(SP x) ")".
	enc.Special('(')
	for _, addr := range l {
		enc.Special('(')
		writeNString(enc, mime.QEncoding.Encode("utf-8", addr.Name))
		enc.SP()
		writeNString(enc, addr.Route)
		enc.SP()
		if addr.IsGroupStart() {
			writeNString(enc, encodeGroupName(addr.Mailbox))
		} else {
			writeNString(enc, addr.Mailbox)
		}
		enc.SP()
		writeNString(enc, addr.Host)
		enc.Special(')')
	}
	enc.Special(')')
}

// encodeGroupName encodes the decoded group phrase in addr-mailbox.
func encodeGroupName(name string) string {
	encoded := mime.QEncoding.Encode("utf-8", name)
	if encoded != name || !strings.Contains(name, "=?") {
		return encoded
	}

	// Go's MIME encoders leave printable ASCII alone. A quoted literal
	// such as "=?utf-8?q?literal?=" would then be decoded a second time
	// by the client. Wrap the entire name to preserve spaces between words.
	// 45 ASCII bytes produce 60 base64 characters, within RFC 2047's
	// 75-character limit including the charset and delimiters.
	var buf []byte
	for len(name) > 0 {
		if len(buf) > 0 {
			buf = append(buf, ' ')
		}
		n := min(45, len(name))
		buf = append(buf, "=?utf-8?b?"...)
		buf = base64.StdEncoding.AppendEncode(buf, []byte(name[:n]))
		buf = append(buf, "?="...)
		name = name[n:]
	}
	return string(buf)
}

func writeNString(enc *imapwire.Encoder, s string) {
	if s == "" {
		enc.NIL()
	} else {
		enc.String(s)
	}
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

func writeBodyStructure(enc *imapwire.Encoder, bs imap.BodyStructure, extended bool) {
	enc.Special('(')
	switch bs := bs.(type) {
	case *imap.BodyStructureSinglePart:
		writeBodyType1part(enc, bs, extended)
	case *imap.BodyStructureMultiPart:
		writeBodyTypeMpart(enc, bs, extended)
	default:
		panic(fmt.Errorf("unknown body structure type %T", bs))
	}
	enc.Special(')')
}

func writeBodyType1part(enc *imapwire.Encoder, bs *imap.BodyStructureSinglePart, extended bool) {
	enc.String(bs.Type).SP().String(bs.Subtype).SP()
	writeBodyFldParam(enc, bs.Params)
	enc.SP()
	writeNString(enc, bs.ID)
	enc.SP()
	writeNString(enc, bs.Description)
	enc.SP()
	if bs.Encoding == "" {
		enc.String("7bit")
	} else {
		// Outlook for iOS chokes on upper-case encodings
		enc.String(imapwire.ToLowerASCII(bs.Encoding))
	}
	enc.SP().Number(bs.Size)

	if msg := bs.MessageRFC822; msg != nil {
		enc.SP()
		writeEnvelope(enc, msg.Envelope)
		enc.SP()
		writeBodyStructure(enc, msg.BodyStructure, extended)
		enc.SP().Number64(msg.NumLines)
	} else if text := bs.Text; text != nil {
		enc.SP().Number64(text.NumLines)
	} else if imapwire.EqualFoldASCII(bs.Type, "text") {
		// body-fld-lines is mandatory for a text part (RFC 9051 body-type-text).
		// A backend that hands us a "text" part with no line count -- typically a
		// synthetic structure built for a message it could not parse -- would
		// otherwise put the extension section where the count belongs, and clients
		// fail the entire FETCH response on it. Report zero: the count is a lie no
		// client acts on, whereas malformed output costs every message in the
		// response.
		enc.SP().Number64(0)
	}

	if !extended {
		return
	}
	ext := bs.Extended

	enc.SP()
	enc.NIL() // MD5
	enc.SP()
	writeBodyFldDsp(enc, ext.Disposition)
	enc.SP()
	writeBodyFldLang(enc, ext.Language)
	enc.SP()
	writeNString(enc, ext.Location)
}

func writeBodyTypeMpart(enc *imapwire.Encoder, bs *imap.BodyStructureMultiPart, extended bool) {
	if len(bs.Children) == 0 {
		// RFC 3501 body-type-mpart requires "1*body" (at least one child).
		// A zero-children BodyStructureMultiPart is invalid, but may arrive
		// from a backend that persisted body structures before
		// extractBodyStructure was fixed to inject a synthetic child.
		// Synthesize a placeholder here rather than panicking so that stale
		// cached data does not crash the server.
		writeBodyStructure(enc, &imap.BodyStructureSinglePart{
			Type:     "text",
			Subtype:  "plain",
			Params:   map[string]string{"charset": "utf-8"},
			Extended: &imap.BodyStructureSinglePartExt{},
		}, extended)
	} else {
		for _, child := range bs.Children {
			// ABNF for body-type-mpart doesn't have SP between body entries, and
			// Outlook for iOS chokes on SP
			writeBodyStructure(enc, child, extended)
		}
	}

	enc.SP().String(bs.Subtype)

	if !extended {
		return
	}
	ext := bs.Extended

	enc.SP()
	writeBodyFldParam(enc, ext.Params)
	enc.SP()
	writeBodyFldDsp(enc, ext.Disposition)
	enc.SP()
	writeBodyFldLang(enc, ext.Language)
	enc.SP()
	writeNString(enc, ext.Location)
}

func writeBodyFldParam(enc *imapwire.Encoder, params map[string]string) {
	if len(params) == 0 {
		enc.NIL()
		return
	}

	var l []string
	for k := range params {
		l = append(l, k)
	}
	sort.Strings(l)

	enc.List(len(l), func(i int) {
		k := l[i]
		v := params[k]
		enc.String(k).SP().String(v)
	})
}

func writeBodyFldDsp(enc *imapwire.Encoder, disp *imap.BodyStructureDisposition) {
	if disp == nil {
		enc.NIL()
		return
	}

	enc.Special('(').String(disp.Value).SP()
	writeBodyFldParam(enc, disp.Params)
	enc.Special(')')
}

func writeBodyFldLang(enc *imapwire.Encoder, l []string) {
	if len(l) == 0 {
		enc.NIL()
	} else {
		enc.List(len(l), func(i int) {
			enc.String(l[i])
		})
	}
}
