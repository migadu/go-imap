package imapwire

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/internal/imapnum"
	"github.com/migadu/go-imap/internal/utf7"
)

// This limits the max list nesting depth to prevent stack overflow.
const maxListDepth = 1000

// IsAtomChar returns true if ch is an ATOM-CHAR.
func IsAtomChar(ch byte) bool {
	switch ch {
	case '(', ')', '{', ' ', '%', '*', '"', '\\', ']':
		return false
	default:
		return !unicode.IsControl(rune(ch))
	}
}

// Is non-empty char
func isAStringChar(ch byte) bool {
	return IsAtomChar(ch) || ch == ']'
}

// ErrMaxSize is the decoder's error once it has read more than
// Decoder.MaxSize.
var ErrMaxSize = errors.New("imapwire: max size exceeded")

// DecoderExpectError is an error due to the Decoder.Expect family of methods.
type DecoderExpectError struct {
	Message string
}

func (err *DecoderExpectError) Error() string {
	return fmt.Sprintf("imapwire: %v", err.Message)
}

// A Decoder reads IMAP data.
//
// There are multiple families of methods:
//
//   - Methods directly named after IMAP grammar elements attempt to decode
//     said element, and return false if it's another element.
//   - "Expect" methods do the same, but set the decoder error (see Err) on
//     failure.
type Decoder struct {
	// CheckLiteralFunc is called before reading any literal payload, including
	// streamed literals. An error refuses the literal and stops decoding.
	CheckLiteralFunc func(size int64) error
	// CheckBufferedLiteralFunc is called when a literal is about to be decoded
	// and needs to be fully buffered in memory.
	CheckBufferedLiteralFunc func(size int64, nonSync bool) error
	// MaxSize defines a maximum number of bytes to be read from the input.
	// Literals are ignored.
	MaxSize int64
	// QuotedUTF8 selects UTF-8 mode, under the conditions documented on
	// Encoder.QuotedUTF8: ExpectMailbox then takes names verbatim instead of
	// decoding modified UTF-7. Quoted strings accept 8-bit bytes either way.
	QuotedUTF8 bool
	// UTF8Accept selects the additional mailbox-name restrictions of RFC 6855
	// section 3 on a server after ENABLE UTF8=ACCEPT.
	UTF8Accept bool

	r    *bufio.Reader
	side ConnSide
	err  error

	// literal is set while a LiteralReader is open.
	//
	// pendingLiteral holds the still-unread octets of a NON-SYNCHRONIZING
	// literal that was announced but abandoned — one whose size the caller
	// refused, or one left behind by a failing command. Those octets are on the
	// wire already and are part of the command being read (RFC 9051 §2.2.1), so
	// DiscardLine skips them rather than letting the next command start inside
	// them. Synchronizing literals are never recorded: the client is waiting
	// for a continuation request that the failing command never sends, so
	// nothing was transmitted and there is nothing to skip.
	//
	// The count is only trustworthy because abandoning a literal also sets the
	// decoder error, which stops the parser from consuming any more of the
	// payload behind DiscardLine's back.
	literal        bool
	pendingLiteral int64

	// discarding is set while DiscardLine is skipping the rest of a failed
	// command: it is the one reader allowed to run after an error.
	discarding bool

	// desynced records that the command stream could not be resynchronised:
	// octets of the current command remain in the stream and cannot safely be
	// skipped. The connection has to be torn down; see Desynchronized.
	desynced bool

	// readFailed records that a read from the underlying reader failed (a
	// timeout, a closed connection) while decoding. The line being read was
	// cut short, so its end -- and whether a non-synchronizing literal
	// announcement sits there -- is unknown; see DiscardLine.
	readFailed bool

	crlf             bool
	listDepth        int
	readBytes        int64
	literalBytes     int64
	nonSyncState     uint8
	prevNonSyncState uint8
}

func nextNonSyncState(state uint8, b byte) uint8 {
	switch {
	case b == '{':
		return 1
	case b >= '0' && b <= '9':
		if state == 1 || state == 2 {
			return 2
		}
	case b == '+':
		if state == 2 {
			return 3
		}
	case b == '}':
		if state == 3 {
			return 4
		}
	}
	return 0
}

// NewDecoder creates a new decoder.
func NewDecoder(r *bufio.Reader, side ConnSide) *Decoder {
	return &Decoder{r: r, side: side}
}

func (dec *Decoder) mustUnreadByte() {
	if err := dec.r.UnreadByte(); err != nil {
		panic(fmt.Errorf("imapwire: failed to unread byte: %v", err))
	}
	dec.readBytes--
	dec.nonSyncState = dec.prevNonSyncState
}

// Err returns the decoder error, if any.
func (dec *Decoder) Err() error {
	return dec.err
}

// ResetCount resets the running byte counter used by MaxSize.
//
// A long-lived decoder (e.g. the client's, which is reused for every response
// on a connection) must call this at the start of each logical unit so that
// MaxSize acts as a per-unit budget rather than a cumulative cap that would
// eventually trip on a healthy connection. Literal bytes are not counted, so
// this does not affect large streamed payloads.
func (dec *Decoder) ResetCount() {
	dec.readBytes = 0
	dec.literalBytes = 0
}

// ReadCount returns syntax bytes read and literal payload bytes announced
// since ResetCount. Only syntax bytes count towards MaxSize.
func (dec *Decoder) ReadCount() (syntax, literals int64) {
	return dec.readBytes, dec.literalBytes
}

func (dec *Decoder) returnErr(err error) bool {
	if err == nil {
		return true
	}
	if dec.err == nil {
		dec.err = err
	}
	return false
}

func (dec *Decoder) readByte() (byte, bool) {
	// Once the decode has failed, stop consuming input. Parsers routinely try
	// one syntactic form after another, and without this a failed literal would
	// send the next attempt straight into the literal's payload — reading data
	// as syntax, or blocking on octets a client is waiting for a continuation
	// request to send. Only DiscardLine reads past an error, to resynchronise.
	if dec.err != nil && !dec.discarding {
		return 0, false
	}
	if dec.MaxSize > 0 && dec.readBytes > dec.MaxSize {
		return 0, dec.failMaxSize()
	}
	if dec.literal {
		return 0, dec.returnErr(fmt.Errorf("imapwire: cannot decode while a literal is open"))
	}
	dec.crlf = false
	b, err := dec.r.ReadByte()
	if err != nil {
		dec.readFailed = true
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return b, dec.returnErr(err)
	}
	dec.readBytes++
	dec.prevNonSyncState = dec.nonSyncState
	dec.nonSyncState = nextNonSyncState(dec.nonSyncState, b)
	return b, true
}

func (dec *Decoder) acceptByte(want byte) bool {
	got, ok := dec.readByte()
	if !ok {
		return false
	} else if got != want {
		dec.mustUnreadByte()
		return false
	}
	return true
}

// NextByteIs reports whether the next byte is want, without consuming it.
//
// It is a lookahead for grammars where the production depends on what follows
// rather than on what has already been read. On a read error it returns false
// and sets the decoder error, like any other accept.
func (dec *Decoder) NextByteIs(want byte) bool {
	if !dec.acceptByte(want) {
		return false
	}
	dec.mustUnreadByte()
	return true
}

// NextByteIsDigit reports whether the next byte is a decimal digit, without
// consuming it: whether a number starts here.
//
// It is the lookahead for a grammar with a number or another form, to be
// followed by ExpectNumber or one of its siblings, which report a number too
// large for its type. Number and its siblings cannot serve: they read the
// digits of such a number and return false, as when there is none. On a read
// error it returns false and sets the decoder error.
func (dec *Decoder) NextByteIsDigit() bool {
	ch, ok := dec.readByte()
	if !ok {
		return false
	}
	dec.mustUnreadByte()
	return ch >= '0' && ch <= '9'
}

// NextBytesFold reports whether the input continues with s, compared with
// ASCII case folding, without consuming anything.
//
// It looks ahead one byte at a time and stops at the first byte that rules s
// out, so it never waits for input a client has no reason to send: a single
// Peek(len(s)) would hold a command line shorter than s until the read
// deadline. On a read error it returns false and sets the decoder error, like
// NextByteIs.
func (dec *Decoder) NextBytesFold(s string) bool {
	if dec.err != nil && !dec.discarding {
		return false
	}
	if dec.MaxSize > 0 && dec.readBytes > dec.MaxSize {
		return dec.failMaxSize()
	}
	if dec.literal {
		return dec.returnErr(fmt.Errorf("imapwire: cannot decode while a literal is open"))
	}
	for i := 1; i <= len(s); i++ {
		if dec.MaxSize > 0 && int64(i-1) > dec.MaxSize-dec.readBytes {
			return dec.failMaxSize()
		}
		b, err := dec.r.Peek(i)
		if err != nil {
			dec.readFailed = true
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return dec.returnErr(err)
		}
		if foldASCII(b[i-1]) != foldASCII(s[i-1]) {
			return false
		}
	}
	return true
}

func foldASCII(ch byte) byte {
	if 'a' <= ch && ch <= 'z' {
		return ch - 'a' + 'A'
	}
	return ch
}

// EOF returns true if end-of-file is reached.
//
// A read failure that is not io.EOF -- a timeout, a reset connection, a TLS
// record error -- is recorded on the decoder and reported as false, i.e. as
// "not at EOF". Callers that branch on EOF alone therefore go on to parse from
// a connection that is already broken; they get the right error in the end,
// because the recorded one wins over anything found later, but they should
// check Err() if they want to fail at the cause.
func (dec *Decoder) EOF() bool {
	if dec.err != nil && !dec.discarding {
		return false
	}
	if dec.literal {
		return dec.returnErr(fmt.Errorf("imapwire: cannot decode while a literal is open"))
	}
	_, err := dec.r.Peek(1)
	if err == io.EOF {
		return true
	} else if err != nil {
		dec.readFailed = true
		return dec.returnErr(err)
	}
	return false
}

func (dec *Decoder) failMaxSize() bool {
	if dec.discarding {
		dec.err = ErrMaxSize
		return false
	}
	return dec.returnErr(ErrMaxSize)
}

// EmptyLine consumes an empty physical line ("\n" or "\r\n") and reports
// whether there was one, without consuming a leading space or a bare CR
// followed by anything else.
func (dec *Decoder) EmptyLine() bool {
	if dec.err != nil && !dec.discarding {
		return false
	}
	if dec.MaxSize > 0 && dec.readBytes > dec.MaxSize {
		return dec.failMaxSize()
	}
	if dec.literal {
		return dec.returnErr(fmt.Errorf("imapwire: cannot decode while a literal is open"))
	}
	b, err := dec.r.Peek(1)
	if err != nil {
		if err != io.EOF {
			dec.readFailed = true
			dec.returnErr(err)
		}
		return false
	}
	switch b[0] {
	case '\n':
		_, _ = dec.r.Discard(1)
		dec.readBytes++
		dec.crlf = true
		dec.nonSyncState = 0
		dec.prevNonSyncState = 0
		return true
	case '\r':
		if dec.MaxSize > 0 && dec.readBytes >= dec.MaxSize {
			return dec.failMaxSize()
		}
		b2, err := dec.r.Peek(2)
		if err != nil {
			if err != io.EOF {
				dec.readFailed = true
				dec.returnErr(err)
			}
			return false
		}
		if b2[1] == '\n' {
			_, _ = dec.r.Discard(2)
			dec.readBytes += 2
			dec.crlf = true
			dec.nonSyncState = 0
			dec.prevNonSyncState = 0
			return true
		}
	}
	return false
}

// Expect sets the decoder error if ok is false.
func (dec *Decoder) Expect(ok bool, name string) bool {
	if !ok {
		msg := fmt.Sprintf("expected %v", name)
		if dec.r.Buffered() > 0 {
			b, _ := dec.r.Peek(1)
			msg += fmt.Sprintf(", got %q", b)
		}
		return dec.returnErr(&DecoderExpectError{Message: msg})
	}
	return true
}

func (dec *Decoder) SP() bool {
	if dec.acceptByte(' ') {
		// https://github.com/emersion/go-imap/issues/571
		b, ok := dec.readByte()
		if !ok {
			return false
		}
		dec.mustUnreadByte()
		return b != '\r' && b != '\n'
	}

	// Special case: SP is optional if the next field is a parenthesized list
	b, ok := dec.readByte()
	if !ok {
		return false
	}
	dec.mustUnreadByte()
	return b == '('
}

func (dec *Decoder) ExpectSP() bool {
	return dec.Expect(dec.SP(), "SP")
}

func (dec *Decoder) CRLF() bool {
	dec.acceptByte(' ')  // https://github.com/emersion/go-imap/issues/540
	dec.acceptByte('\r') // be liberal in what we receive and accept lone LF
	if !dec.acceptByte('\n') {
		return false
	}
	dec.crlf = true
	return true
}

func (dec *Decoder) ExpectCRLF() bool {
	return dec.Expect(dec.CRLF(), "CRLF")
}

// expectLiteralCRLF reads the line ending after a literal's closing '}'.
//
// On the client side it uses ExpectCRLF, preserving the trailing-space leniency
// for non-conformant server responses (emersion/go-imap#540). On the server
// side a literal announcement requires CR LF (or a lone LF) directly after '}'
// (RFC 9051 §9: literal = "{" number64 ["+"] "}" CRLF *CHAR8; RFC 7888 §3:
// "immediately preceding the CRLF").
func (dec *Decoder) expectLiteralCRLF() bool {
	if dec.side != ConnSideServer {
		return dec.ExpectCRLF()
	}
	dec.acceptByte('\r')
	if !dec.acceptByte('\n') {
		return dec.Expect(false, "CRLF")
	}
	dec.crlf = true
	return true
}

func (dec *Decoder) Func(ptr *string, valid func(ch byte) bool) bool {
	var sb strings.Builder
	for {
		b, ok := dec.readByte()
		if !ok {
			return false
		}

		if !valid(b) {
			dec.mustUnreadByte()
			break
		}

		sb.WriteByte(b)
	}
	if sb.Len() == 0 {
		return false
	}
	*ptr = sb.String()
	return true
}

func (dec *Decoder) Atom(ptr *string) bool {
	return dec.Func(ptr, IsAtomChar)
}

func (dec *Decoder) ExpectAtom(ptr *string) bool {
	return dec.Expect(dec.Atom(ptr), "atom")
}

func (dec *Decoder) ExpectNIL() bool {
	var s string
	return dec.ExpectAtom(&s) && dec.Expect(EqualFoldASCII(s, "NIL"), "NIL")
}

func (dec *Decoder) Special(b byte) bool {
	return dec.acceptByte(b)
}

// PeekSpecial reports whether the next byte is b, without consuming it.
func (dec *Decoder) PeekSpecial(b byte) bool {
	got, ok := dec.readByte()
	if !ok {
		return false
	}
	dec.mustUnreadByte()
	return got == b
}

func (dec *Decoder) ExpectSpecial(b byte) bool {
	return dec.Expect(dec.Special(b), fmt.Sprintf("'%v'", string(b)))
}

func (dec *Decoder) Text(ptr *string) bool {
	var sb strings.Builder
	for {
		b, ok := dec.readByte()
		if !ok {
			return false
		} else if b == '\r' || b == '\n' {
			dec.mustUnreadByte()
			break
		}
		sb.WriteByte(b)
	}
	if sb.Len() == 0 {
		return false
	}
	*ptr = sb.String()
	return true
}

func (dec *Decoder) ExpectText(ptr *string) bool {
	return dec.Expect(dec.Text(ptr), "text")
}

// DiscardUntilByte skips bytes on the current line up to untilCh (or CR/LF),
// leaving the stopping byte unread so the caller never crosses a line boundary.
func (dec *Decoder) DiscardUntilByte(untilCh byte) {
	for {
		ch, ok := dec.readByte()
		if !ok {
			return
		} else if ch == untilCh || ch == '\r' || ch == '\n' {
			dec.mustUnreadByte()
			return
		}
	}
}

// MaxDiscardLiteralSize bounds how many octets of a non-synchronizing literal
// DiscardLine drains while recovering from a command error. It is well above
// the 4096-octet cap LITERAL- puts on non-synchronizing literals; a larger one
// is refused rather than read, so recovery can never be turned into an
// unbounded read.
const MaxDiscardLiteralSize = 64 << 10

// DiscardLine skips the remainder of the current line, so that the next
// command can be read from a clean position.
//
// The still-unread octets of a non-synchronizing literal announced by this line
// are skipped too: they are part of the command being read (RFC 9051 §2.2.1),
// and leaving them in the stream would make the next command start inside
// client-supplied data. When they cannot be skipped — too many to read, or a
// literal whose announcement was never parsed — the stream is marked
// desynchronised instead of guessing; see Desynchronized.
//
// So is a server-side stream on which a read failed before the end of the
// line, whether while decoding the command or while skipping here. The line
// was cut short: what the client sends next continues it, and if it ends in a
// non-synchronizing literal announcement (RFC 7888 §3) that continuation is
// followed by client data. A read deadline that is renewed for the next
// command must not turn either into commands.
func (dec *Decoder) DiscardLine() {
	if dec.desynced {
		return
	}
	if dec.side == ConnSideServer && dec.readFailed {
		dec.desynced = true
		return
	}
	dec.discarding = true
	defer func() { dec.discarding = false }()

	if n := dec.pendingLiteral; n > 0 {
		dec.pendingLiteral = 0
		if n > MaxDiscardLiteralSize {
			dec.desynced = true
			return
		}
		if _, err := io.CopyN(io.Discard, dec.r, n); err != nil {
			dec.returnErr(err)
			dec.desynced = true
			return
		}
		// The rest of the command follows the literal octets.
		dec.crlf = false
	}

	if dec.crlf {
		return
	}

	priorNonSync := dec.nonSyncState == 4
	var text string
	dec.Text(&text)
	// Text stops at a bare CR too. Only a complete line ending makes it safe
	// to treat the following input as another command.
	lineEnded := !dec.readFailed && dec.CRLF()

	// A line ending in a non-synchronizing literal announcement that the parser
	// never reached: its octets follow, but their count was never validated by
	// this decoder, so skipping them would be a guess. Refuse to resynchronise.
	// Likewise when the end of the line was never reached.
	endedWithNonSync := EndsWithNonSyncLiteral(text) || (text == "" && priorNonSync)
	if dec.side == ConnSideServer && (!lineEnded || endedWithNonSync) {
		dec.desynced = true
	}
}

// MarkDesynchronized prevents further command recovery when unread input can no
// longer be classified safely. The server must close the connection.
func (dec *Decoder) MarkDesynchronized() {
	dec.desynced = true
}

// Desynchronized reports whether the decoder had to give up on resynchronising
// the stream. The remaining input cannot be trusted to start at a command
// boundary, so the connection must be terminated rather than kept in service.
func (dec *Decoder) Desynchronized() bool {
	return dec.desynced
}

// EndsWithNonSyncLiteral reports whether text ends with a non-synchronizing
// literal announcement ("{" 1*DIGIT "+}" immediately preceding the CRLF,
// RFC 7888 §3), including counts that overflow 63 bits.
func EndsWithNonSyncLiteral(text string) bool {
	if !strings.HasSuffix(text, "+}") {
		return false
	}
	start := strings.LastIndexByte(text, '{')
	if start < 0 {
		return false
	}
	digits := text[start+1 : len(text)-2]
	if len(digits) == 0 {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	return true
}

func (dec *Decoder) DiscardValue() bool {
	var s string
	if dec.String(&s) {
		return true
	}

	isList, err := dec.List(func() error {
		if !dec.DiscardValue() {
			return dec.Err()
		}
		return nil
	})
	if err != nil {
		return false
	} else if isList {
		return true
	}

	if dec.Atom(&s) {
		return true
	}

	dec.Expect(false, "value")
	return false
}

func (dec *Decoder) numberStr() (s string, ok bool) {
	var sb strings.Builder
	for {
		ch, ok := dec.readByte()
		if !ok {
			return "", false
		} else if ch < '0' || ch > '9' {
			dec.mustUnreadByte()
			break
		}
		sb.WriteByte(ch)
	}
	if sb.Len() == 0 {
		return "", false
	}
	return sb.String(), true
}

// number reads a number of at most bitSize bits. Without a digit to read it
// returns ok false and no error; a number too large for bitSize is an error.
func (dec *Decoder) number(bitSize int) (v uint64, ok bool, err error) {
	s, ok := dec.numberStr()
	if !ok {
		return 0, false, nil
	}
	v, parseErr := strconv.ParseUint(s, 10, bitSize)
	if parseErr != nil {
		return 0, false, &DecoderExpectError{Message: fmt.Sprintf("number too large for %v bits", bitSize)}
	}
	return v, true, nil
}

// expectNumber is number for the Expect variants. An oversized number is
// reported as such: Expect would name the byte that follows it instead.
func (dec *Decoder) expectNumber(bitSize int, name string) (uint64, bool) {
	v, ok, err := dec.number(bitSize)
	if err != nil {
		return 0, dec.returnErr(err)
	}
	return v, dec.Expect(ok, name)
}

// Number reads a number, if there is one. A number too large for 32 bits is
// read and reported as false, leaving no error: a client tolerates it in an
// optional response code, and skips that code. To choose between a number and
// another form, use NextByteIsDigit and ExpectNumber.
func (dec *Decoder) Number(ptr *uint32) bool {
	v, ok, _ := dec.number(32)
	if !ok {
		return false // also on overflow
	}
	*ptr = uint32(v)
	return true
}

func (dec *Decoder) ExpectNumber(ptr *uint32) bool {
	v, ok := dec.expectNumber(32, "number")
	if ok {
		*ptr = uint32(v)
	}
	return ok
}

func (dec *Decoder) ExpectBodyFldOctets(ptr *uint32) bool {
	// Workaround: some servers incorrectly return "-1" for the body structure
	// size. See:
	// https://github.com/emersion/go-imap/issues/534
	if dec.acceptByte('-') {
		*ptr = 0
		return dec.Expect(dec.acceptByte('1'), "-1 (body-fld-octets workaround)")
	}
	return dec.ExpectNumber(ptr)
}

// ExpectBodyFldLines parses body-fld-lines, the line count of a text or
// message/rfc822 part.
//
// Workaround: the field is mandatory, but some servers send NIL for it -- most
// often when they fall back to a synthetic body structure for a message they
// could not parse, and forget that a "text" part owes a line count. Accept NIL
// as zero: refusing it fails the whole FETCH response, and with it every other
// message in the batch, over one part whose line count nobody needs.
func (dec *Decoder) ExpectBodyFldLines(ptr *int64) bool {
	// number unreads the first non-digit byte, so NIL is still intact here.
	// An oversized count is not NIL, nor the absence of a count.
	v, ok, err := dec.number(63)
	if err != nil {
		return dec.returnErr(err)
	} else if ok {
		*ptr = int64(v)
		return true
	}
	var s string
	if dec.Atom(&s) && EqualFoldASCII(s, "NIL") {
		*ptr = 0
		return true
	}
	return dec.Expect(false, "body-fld-lines")
}

// Number64 reads a number64, if there is one, tolerating one too large as
// Number does.
func (dec *Decoder) Number64(ptr *int64) bool {
	// number64 is an unsigned 63-bit integer (RFC 9051 Section 9).
	v, ok, _ := dec.number(63)
	if !ok {
		return false // also on overflow
	}
	*ptr = int64(v)
	return true
}

func (dec *Decoder) ExpectNumber64(ptr *int64) bool {
	v, ok := dec.expectNumber(63, "number64")
	if ok {
		*ptr = int64(v)
	}
	return ok
}

// ModSeq reads a mod-sequence value, if there is one, tolerating one too large
// as Number does.
func (dec *Decoder) ModSeq(ptr *uint64) bool {
	v, ok, _ := dec.number(64)
	if !ok {
		return false // also on overflow
	}
	*ptr = v
	return true
}

// ExpectModSeq reads a mod-sequence in a server response, tolerating 0 and any
// 64-bit value. A command's mod-sequence is read with ExpectModSequenceValue
// or ExpectModSequenceValzer, which keep to the 63-bit range of RFC 7162
// Section 7.
func (dec *Decoder) ExpectModSeq(ptr *uint64) bool {
	v, ok := dec.expectNumber(64, "mod-sequence-value")
	if ok {
		*ptr = v
	}
	return ok
}

// ExpectModSequenceValue reads a mod-sequence-value: "Positive unsigned 63-bit
// integer ... (1 <= n <= 9,223,372,036,854,775,807)" (RFC 7162 Section 7).
func (dec *Decoder) ExpectModSequenceValue(ptr *uint64) bool {
	v, ok := dec.expectNumber(63, "mod-sequence-value")
	if !ok {
		return false
	}
	if v == 0 {
		return dec.returnErr(&DecoderExpectError{Message: "expected mod-sequence-value, got 0"})
	}
	*ptr = v
	return true
}

// ExpectModSequenceValzer reads a mod-sequence-valzer, "0" /
// mod-sequence-value (RFC 7162 Section 7): 0 is allowed, the upper bound is
// still 2^63-1.
func (dec *Decoder) ExpectModSequenceValzer(ptr *uint64) bool {
	v, ok := dec.expectNumber(63, "mod-sequence-valzer")
	if ok {
		*ptr = v
	}
	return ok
}

type quotedMode uint8

const (
	quotedDefault quotedMode = iota
	quotedAllowStrayQuotes
	quotedMailbox // keep the backslash of an invalid escape in a response
)

func (dec *Decoder) Quoted(ptr *string) bool {
	return dec.quoted(ptr, quotedDefault)
}

// maxStrayQuotes bounds the recovery in quoted: the malformation seen in the
// wild is a doubled empty string ("" written as """"), so two is enough, and a
// bound keeps a hostile peer from making us discard an unbounded run.
const maxStrayQuotes = 2

func (dec *Decoder) quoted(ptr *string, mode quotedMode) bool {
	if !dec.Special('"') {
		return false
	}
	var sb strings.Builder
	for {
		ch, ok := dec.readByte()
		if !ok {
			return false
		}
		if ch == '\r' || ch == '\n' {
			dec.mustUnreadByte()
			return dec.Expect(false, `'"'`)
		}

		if ch == '"' {
			break
		}

		if ch == '\\' {
			ch, ok = dec.readByte()
			if !ok {
				return false
			}
			// RFC 9051 §9 permits only DQUOTE and backslash here. Reject
			// malformed commands instead of silently rewriting a mailbox
			// name, while retaining tolerance for nonconforming responses.
			valid := ch == '"' || ch == '\\'
			if ch == '\r' || ch == '\n' || (dec.side == ConnSideServer && !valid) {
				dec.mustUnreadByte()
				return dec.Expect(false, "quoted-specials")
			}
			// Without its backslash, the name could be the one of another
			// mailbox. The peer most likely forgot to escape it.
			if mode == quotedMailbox && !valid {
				sb.WriteByte('\\')
			}
		}

		sb.WriteByte(ch)
	}

	if mode == quotedAllowStrayQuotes {
		// A conformant peer always follows the closing quote with a delimiter
		// (SP, '(', ')', ']' or CRLF), so a '"' here means the peer emitted a
		// malformed token and the rest of the response would decode against the
		// wrong offsets. Swallowing the stray run costs nothing on conformant
		// input and keeps one bad field from failing the whole response.
		//
		// Peek rather than readByte: hitting the end of the input here is not
		// an error, and must not set the decoder error.
		for i := 0; i < maxStrayQuotes; i++ {
			if dec.MaxSize > 0 && dec.readBytes > dec.MaxSize {
				break
			}
			b, err := dec.r.Peek(1)
			if err != nil {
				if err != io.EOF {
					dec.readFailed = true
					return dec.returnErr(err)
				}
				break
			}
			if b[0] != '"' {
				break
			}
			_, _ = dec.r.Discard(1)
			dec.readBytes++
			dec.prevNonSyncState = 0
		}
	}

	*ptr = sb.String()
	return true
}

// ExpectNStringAllowStrayQuotes is ExpectNString, tolerating a malformed quoted
// string that carries stray trailing quotes. Use it only for fields where a
// non-conformant server has been observed in the wild and the value is not
// load-bearing.
func (dec *Decoder) ExpectNStringAllowStrayQuotes(ptr *string) bool {
	var s string
	if dec.Atom(&s) {
		if !dec.Expect(EqualFoldASCII(s, "NIL"), "nstring") {
			return false
		}
		*ptr = ""
		return true
	}
	if dec.quoted(ptr, quotedAllowStrayQuotes) || dec.Literal(ptr) {
		return true
	}
	return dec.Expect(false, "string")
}

// ExpectStringAllowStrayQuotes is ExpectString with the same tolerance as
// ExpectNStringAllowStrayQuotes.
func (dec *Decoder) ExpectStringAllowStrayQuotes(ptr *string) bool {
	if dec.quoted(ptr, quotedAllowStrayQuotes) || dec.Literal(ptr) {
		return true
	}
	return dec.Expect(false, "string")
}

func (dec *Decoder) ExpectAString(ptr *string) bool {
	return dec.expectAString(ptr, quotedDefault)
}

func (dec *Decoder) expectAString(ptr *string, mode quotedMode) bool {
	if dec.quoted(ptr, mode) {
		return true
	}
	if dec.Literal(ptr) {
		return true
	}
	// We cannot do dec.Atom(ptr) here because sometimes mailbox names are unquoted,
	// and they can contain special characters like `]`.
	return dec.Expect(dec.Func(ptr, isAStringChar), "ASTRING-CHAR")
}

// String reads a quoted string or a literal.
//
// It is NOT a safe probe: the literal path records a decode error when the
// literal is malformed, refused by a CheckBufferedLiteralFunc, or over the size
// cap, and the decoder stops reading input once an error is recorded. Callers
// that try String and then fall back to another syntactic form must propagate a
// recorded Err() rather than treat the false as "not this form". Use NextByteIs
// to choose between forms without consuming input.
func (dec *Decoder) String(ptr *string) bool {
	return dec.Quoted(ptr) || dec.Literal(ptr)
}

func (dec *Decoder) ExpectString(ptr *string) bool {
	return dec.Expect(dec.String(ptr), "string")
}

func (dec *Decoder) ExpectNString(ptr *string) bool {
	var s string
	if dec.Atom(&s) {
		if !dec.Expect(EqualFoldASCII(s, "NIL"), "nstring") {
			return false
		}
		*ptr = ""
		return true
	}
	return dec.ExpectString(ptr)
}

func (dec *Decoder) ExpectNStringReader() (lit *LiteralReader, nonSync, ok bool) {
	var s string
	if dec.Atom(&s) {
		if !dec.Expect(EqualFoldASCII(s, "NIL"), "nstring") {
			return nil, false, false
		}
		return nil, true, true
	}
	// TODO: read quoted string as a string instead of buffering
	if dec.Quoted(&s) {
		return newLiteralReaderFromString(s), true, true
	}
	if lit, nonSync, ok = dec.LiteralReader(); ok {
		return lit, nonSync, true
	} else {
		return nil, false, dec.Expect(false, "nstring")
	}
}

// List reads a parenthesized list, calling f for each element, and reports
// whether there was one. It accepts an empty list "()": where the grammar
// requires an element, "(" x *(SP x) ")", use NonEmptyList.
func (dec *Decoder) List(f func() error) (isList bool, err error) {
	return dec.list(f, true)
}

// NonEmptyList is List for a list that must hold an element, "(" x *(SP x)
// ")": an empty list "()" is a syntax error.
func (dec *Decoder) NonEmptyList(f func() error) (isList bool, err error) {
	return dec.list(f, false)
}

func (dec *Decoder) list(f func() error, allowEmpty bool) (isList bool, err error) {
	if !dec.Special('(') {
		return false, nil
	}
	dec.skipExtraListSP()
	if !allowEmpty && dec.PeekSpecial(')') {
		dec.Expect(false, "list element")
		return true, dec.Err()
	}
	if dec.Special(')') {
		return true, nil
	}

	dec.listDepth++
	defer func() {
		dec.listDepth--
	}()

	if dec.listDepth >= maxListDepth {
		return false, fmt.Errorf("imapwire: exceeded max depth")
	}

	for {
		if err := f(); err != nil {
			return true, err
		}

		if dec.Special(')') {
			return true, nil
		} else if !dec.ExpectSP() {
			return true, dec.Err()
		}
		if dec.skipExtraListSP() && dec.Special(')') {
			return true, nil
		}
	}
}

// skipExtraListSP skips the SPs some servers put inside a parenthesized list
// where the grammar has none or one: "( \HasNoChildren)", "(\Seen  \Draft)",
// "(MESSAGES 11 UNSEEN 7 )". It reports whether this decoder tolerates them.
//
// Only a client does. A server keeps the grammar and answers such a list from
// a client with BAD, as it always has. Only literal SP bytes are consumed:
// SP() would report true without consuming before a "(".
func (dec *Decoder) skipExtraListSP() bool {
	if dec.side != ConnSideClient {
		return false
	}
	for dec.Special(' ') {
	}
	return true
}

func (dec *Decoder) ExpectList(f func() error) error {
	return dec.expectList(dec.List(f))
}

// ExpectNonEmptyList is ExpectList for a list that must hold an element, as
// NonEmptyList.
func (dec *Decoder) ExpectNonEmptyList(f func() error) error {
	return dec.expectList(dec.NonEmptyList(f))
}

func (dec *Decoder) expectList(isList bool, err error) error {
	if err != nil {
		return err
	} else if !dec.Expect(isList, "(") {
		return dec.Err()
	}
	return nil
}

func (dec *Decoder) ExpectNList(f func() error) error {
	var s string
	if dec.Atom(&s) {
		if !dec.Expect(EqualFoldASCII(s, "NIL"), "NIL") {
			return dec.Err()
		}
		return nil
	}
	return dec.ExpectList(f)
}

// DecodeMailbox decodes a mailbox name or LIST pattern after the caller
// has read the string. Leave INBOX canonicalization to ExpectMailbox.
func (dec *Decoder) DecodeMailbox(name string) (string, error) {
	if !dec.QuotedUTF8 {
		return utf7.Decode(name)
	}
	// In UTF-8 mode '&' is ordinary mailbox text. A server must reject
	// invalid UTF-8 and C1 controls (RFC 9051 §5.1 and RFC 5198 §2).
	// Preserve the client's tolerance of existing server responses.
	if dec.side != ConnSideServer {
		return name, nil
	}
	if !utf8.ValidString(name) {
		return "", errors.New("invalid UTF-8")
	}
	for _, r := range name {
		if r >= 0x80 && r <= 0x9f {
			return "", errors.New("invalid control character")
		}
		if dec.UTF8Accept && (r < 0x20 || r == 0x7f || r == '\u2028' || r == '\u2029') {
			return "", errors.New("invalid UTF8=ACCEPT mailbox character")
		}
	}
	return name, nil
}

func (dec *Decoder) ExpectMailbox(ptr *string) bool {
	var name string
	if !dec.expectAString(&name, quotedMailbox) {
		return false
	}
	if EqualFoldASCII(name, "INBOX") {
		*ptr = "INBOX"
		return true
	}

	name, err := dec.DecodeMailbox(name)
	if err != nil {
		// A malformed mailbox name is a syntax error: the command loop
		// answers BAD for an expect error, NO [SERVERBUG] for anything else.
		return dec.returnErr(&DecoderExpectError{
			Message: fmt.Sprintf("invalid mailbox name: %v", err),
		})
	}
	*ptr = name
	return true
}

func (dec *Decoder) ExpectUID(ptr *imap.UID) bool {
	var num uint32
	if !dec.ExpectNumber(&num) {
		return false
	}
	*ptr = imap.UID(num)
	return true
}

func (dec *Decoder) ExpectNumSet(kind NumKind, ptr *imap.NumSet) bool {
	if dec.Special('$') {
		*ptr = imap.SearchRes()
		return true
	}

	var s string
	if !dec.Expect(dec.Func(&s, isNumSetChar), "sequence-set") {
		return false
	}
	numSet, err := imapnum.ParseSet(s)
	if err != nil {
		// Same: the client sent what the grammar does not allow.
		return dec.returnErr(&DecoderExpectError{
			Message: fmt.Sprintf("invalid sequence-set: %v", err),
		})
	}

	switch kind {
	case NumKindSeq:
		*ptr = seqSetFromNumSet(numSet)
	case NumKindUID:
		*ptr = uidSetFromNumSet(numSet)
	}
	return true
}

func (dec *Decoder) ExpectUIDSet(ptr *imap.UIDSet) bool {
	var numSet imap.NumSet
	ok := dec.ExpectNumSet(NumKindUID, &numSet)
	if ok {
		*ptr = numSet.(imap.UIDSet)
	}
	return ok
}

// ExpectSeqSet reads a set of message sequence numbers.
//
// "$" (RFC 5182) names the last SEARCH result, which is a set of UIDs, so it
// is refused here instead of being returned as an empty sequence set.
func (dec *Decoder) ExpectSeqSet(ptr *imap.SeqSet) bool {
	var numSet imap.NumSet
	if !dec.ExpectNumSet(NumKindSeq, &numSet) {
		return false
	}
	seqSet, ok := numSet.(imap.SeqSet)
	if !ok {
		return dec.returnErr(&DecoderExpectError{Message: `expected sequence-set, got "$"`})
	}
	*ptr = seqSet
	return true
}

func isNumSetChar(ch byte) bool {
	return ch == '*' || IsAtomChar(ch)
}

func (dec *Decoder) Literal(ptr *string) bool {
	lit, nonSync, ok := dec.LiteralReader()
	if !ok {
		return false
	}
	// Hard upper bound. The IMAP grammar permits arbitrary literal sizes, but no
	// realistic in-band data needs more than this. Callers can opt in to a
	// looser limit by setting CheckBufferedLiteralFunc.
	const absoluteMaxBufferedLiteral = 4 * 1024 * 1024
	if dec.CheckBufferedLiteralFunc != nil {
		if err := dec.CheckBufferedLiteralFunc(lit.Size(), nonSync); err != nil {
			// Fail the whole decode rather than returning a plain false:
			// callers such as ExpectAString would otherwise fall through to
			// another read and start consuming the literal's payload as IMAP
			// syntax — which both corrupts the command and makes the
			// pending-octet count DiscardLine relies on wrong.
			lit.cancel(nil)
			return dec.returnErr(err)
		}
	} else if lit.Size() > absoluteMaxBufferedLiteral {
		lit.cancel(nil)
		// The peer sent more than is allowed here: a syntax error, which a
		// server answers with BAD, not an internal failure.
		return dec.returnErr(&DecoderExpectError{
			Message: fmt.Sprintf("literal of %d bytes exceeds the %d byte limit", lit.Size(), absoluteMaxBufferedLiteral),
		})
	}
	var sb strings.Builder
	_, err := io.Copy(&sb, lit)
	if err == nil {
		*ptr = sb.String()
	}
	return dec.returnErr(err)
}

func (dec *Decoder) LiteralReader() (lit *LiteralReader, nonSync, ok bool) {
	if !dec.Special('{') {
		return nil, false, false
	}
	// Defer a numeric overflow until after the complete header is validated.
	// A line only announces a non-synchronizing literal when "{" 1*DIGIT "+}"
	// immediately precedes the CRLF (RFC 7888 §3). Anything that fails before
	// then does not announce a literal on this token; DiscardLine still checks
	// the unread remainder of the line in case a later "{N+}" ends it, and
	// gives up on a line that a failed read cut short inside the announcement.
	v, numberOK, numberErr := dec.number(63)
	if !numberOK && numberErr == nil {
		dec.Expect(false, "number64")
		return nil, false, false
	}
	// Refuse obviously hostile sizes. The IMAP grammar permits arbitrary
	// 64-bit literal sizes, but no real client or server can deliver more
	// than 1 GiB in a single literal without orchestration outside the
	// protocol.
	const absoluteMaxLiteralSize = 1 << 30
	if dec.side == ConnSideServer {
		nonSync = dec.acceptByte('+')
	}
	if !dec.ExpectSpecial('}') || !dec.expectLiteralCRLF() {
		return nil, false, false
	}
	dec.nonSyncState = 0
	dec.prevNonSyncState = 0
	if nonSync {
		dec.crlf = false
	}
	if numberErr != nil {
		if nonSync {
			dec.MarkDesynchronized()
		}
		dec.returnErr(numberErr)
		return nil, false, false
	}
	size := int64(v)
	if size < 0 || size > absoluteMaxLiteralSize {
		// Refused on sight, so the peer's syntax: an expect error, which a
		// server answers with BAD. The octets of a non-synchronizing literal
		// are on the wire regardless, in a quantity nobody validated, and the
		// announcement is consumed past the point where DiscardLine could
		// recognise it -- the stream cannot be resynchronised.
		if nonSync {
			dec.desynced = true
		}
		dec.returnErr(&DecoderExpectError{
			Message: fmt.Sprintf("literal size %d out of bounds", size),
		})
		return nil, false, false
	}

	dec.literal = true
	dec.literalBytes += size
	lit = &LiteralReader{
		dec:     dec,
		size:    size,
		nonSync: nonSync,
		r:       newLimitReader(dec.r, size),
	}
	if dec.CheckLiteralFunc != nil {
		if err := dec.CheckLiteralFunc(size); err != nil {
			lit.cancel(nil)
			return nil, nonSync, dec.returnErr(err)
		}
	}
	return lit, nonSync, true
}

func (dec *Decoder) ExpectLiteralReader() (lit *LiteralReader, nonSync bool, err error) {
	lit, nonSync, ok := dec.LiteralReader()
	if !dec.Expect(ok, "literal") {
		return nil, false, dec.Err()
	}
	return lit, nonSync, nil
}

type LiteralReader struct {
	nonSync bool
	dec     *Decoder
	size    int64
	r       io.Reader
	err     error // first error Read returned, io.EOF included
}

func newLiteralReaderFromString(s string) *LiteralReader {
	return &LiteralReader{
		size: int64(len(s)),
		r:    strings.NewReader(s),
	}
}

func (lit *LiteralReader) Size() int64 {
	return lit.size
}

func (lit *LiteralReader) Read(b []byte) (int, error) {
	if lit.err != nil {
		return 0, lit.err
	}
	if lit.dec != nil {
		lit.dec.crlf = false
	}
	n, err := lit.r.Read(b)
	if err == io.EOF {
		lit.cancel(nil)
	} else if err != nil {
		// Any other failure -- an i/o timeout being the common one -- breaks
		// the literal for good. Release it and record the cause, so that later
		// decodes report the i/o error instead of our own "cannot decode while
		// a literal is open".
		lit.cancel(err)
	}
	if err != nil {
		// The literal is over: later reads return the same error and must
		// not reach dec.r again. After a short or failed read the limitReader
		// still has octets left and would read on, while dec.r now belongs to
		// whatever decodes past the literal (in the client, the reader
		// goroutine, running concurrently with the literal's consumer).
		lit.err = err
	}
	return n, err
}

// cancel releases the literal. A non-nil err is recorded as the decoder error,
// first one wins.
func (lit *LiteralReader) cancel(err error) {
	if lit.dec == nil {
		return
	}
	if err != nil {
		lit.dec.returnErr(err)
		// A failed upload may leave a live socket positioned inside a
		// literal, including one whose continuation was already sent. Never
		// resume server command parsing after a literal I/O failure.
		if lit.dec.side == ConnSideServer {
			lit.dec.MarkDesynchronized()
		}
	}
	lit.dec.literal = false
	// A non-synchronizing literal's octets are already on the wire: remember
	// what is left so DiscardLine can skip it instead of parsing it as the next
	// command. A synchronizing literal rejected before its continuation has
	// nothing to skip; an I/O failure after acceptance already made the server
	// stream unusable above.
	if n := lit.remaining(); n > 0 && lit.nonSync {
		lit.dec.pendingLiteral += n
	}
	lit.dec = nil
}

// remaining reports how many octets of the literal have not been read yet.
func (lit *LiteralReader) remaining() int64 {
	if r, ok := lit.r.(*limitReader); ok {
		return r.left
	}
	return 0
}
