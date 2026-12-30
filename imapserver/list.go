package imapserver

import (
	"fmt"
	"slices"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/internal"
	"github.com/migadu/go-imap/internal/imapwire"
	"github.com/migadu/go-imap/internal/utf7"
)

func (c *Conn) handleList(dec *imapwire.Decoder) error {
	ref, pattern, options, syntax, err := readListCmd(c, dec)
	if err != nil {
		if c.checkState(imap.ConnStateAuthenticated) == nil {
			err = preferBadError(c.checkListOptions(options, syntax), err)
		}
		return err
	}

	if err := c.checkState(imap.ConnStateAuthenticated); err != nil {
		return err
	}
	if err := c.checkListOptions(options, syntax); err != nil {
		return err
	}
	if options.ReturnStatus != nil && options.ReturnStatus.HighestModSeq {
		c.markCondStoreEnabled()
	}

	c.commitCondStore()
	// Only basic LIST uses an empty pattern for delimiter discovery.
	// Extended LIST ignores empty patterns (RFC 5258 §3). If none
	// remain, there is nothing to match.
	if syntax.extended && len(pattern) == 0 {
		return nil
	}
	w := &ListWriter{
		conn:    c,
		options: options,
	}
	return c.session.List(c.ctx, w, ref, pattern, options)
}

func (c *Conn) checkListOptions(options *imap.ListOptions, syntax listCommandSyntax) error {
	if options == nil {
		return nil
	}
	// RFC 5258 §3: options are "enabled by a capability string ..., and a
	// client MUST NOT send an option for which the server has not advertised
	// support. A server MUST respond to options it does not recognize with a
	// BAD response." The session cannot tell this syntax apart itself: LSUB
	// reaches it as LIST (SUBSCRIBED RECURSIVEMATCH), and "()" or a one-pattern
	// list as a plain LIST.
	if syntax.extended {
		if err := syntax.checkCaps(options, c.availableCapsSet()); err != nil {
			return err
		}
	}
	if options.ReturnStatus != nil {
		if options.ReturnStatus.NumRecent && c.isIMAP4rev2() {
			return &imap.Error{
				Type: imap.StatusResponseTypeBad,
				Text: "Unknown STATUS data item",
			}
		}
		if options.ReturnStatus.HighestModSeq && !c.supportsCondStore() {
			return newClientBugError("HIGHESTMODSEQ requires CONDSTORE")
		}
	}
	return nil
}

func (c *Conn) handleLSub(dec *imapwire.Decoder) error {
	var ref string
	if !dec.ExpectSP() || !dec.ExpectMailbox(&ref) || !dec.ExpectSP() {
		return dec.Err()
	}
	pattern, err := readListMailbox(dec)
	if err != nil {
		return err
	}
	if !dec.ExpectCRLF() {
		return dec.Err()
	}

	if err := c.checkState(imap.ConnStateAuthenticated); err != nil {
		return err
	}

	// LSUB (RFC 3501 §6.3.9) is dispatched as LIST (SUBSCRIBED RECURSIVEMATCH):
	// with the "%" wildcard it must report a non-subscribed mailbox that has
	// subscribed children, flagged \Noselect. That is exactly the RECURSIVEMATCH
	// CHILDINFO case; writeLSub folds CHILDINFO back into the legacy \Noselect
	// wire form. Requesting RECURSIVEMATCH lets a single session.List
	// implementation serve both LSUB and LIST-EXTENDED without knowing which
	// command it is answering.
	options := &imap.ListOptions{SelectSubscribed: true, SelectRecursiveMatch: true}
	w := &ListWriter{
		conn: c,
		lsub: true,
	}
	return c.session.List(c.ctx, w, ref, []string{pattern}, options)
}

// isExtendedListOptions returns true if the client used LIST-EXTENDED syntax,
// i.e. specified any select or return option.  Extended response data items
// (CHILDINFO, OLDNAME) must not be sent in response to a plain LIST command.
func isExtendedListOptions(opts *imap.ListOptions) bool {
	if opts == nil {
		return false
	}
	return opts.SelectSubscribed || opts.SelectRemote ||
		opts.SelectRecursiveMatch || opts.SelectSpecialUse ||
		opts.ReturnSubscribed || opts.ReturnChildren ||
		opts.ReturnSpecialUse || opts.ReturnStatus != nil ||
		opts.ReturnMetadata != nil
}

// writeList writes a single LIST response line.
//
// opts is the set of options from the LIST command; it is used to gate which
// extended-data items are included in the response.  Pass nil when writing
// LIST data outside of a LIST command context (e.g. inside a SELECT response).
func (c *Conn) writeList(data *imap.ListData, opts *imap.ListOptions) error {
	return c.writeListData(data, opts, isExtendedListOptions(opts))
}

// writeListData writes a single LIST response line. allowOldName forces the
// OLDNAME extended-data item to be included independently of opts — used for the
// unsolicited LIST that accompanies a successful RENAME (RFC 9051 §6.3.6), where
// there is no LIST command whose options could be consulted.
func (c *Conn) writeListData(data *imap.ListData, opts *imap.ListOptions, allowOldName bool) error {
	enc := newResponseEncoder(c)
	defer enc.end()

	return writeListData(enc.Encoder, data, opts, allowOldName)
}

// writeListData encodes a LIST response into an already-open encoder. Callers
// that hold the response encoder (such as SELECT, which writes LIST inside its
// response block) must use this rather than Conn.writeListData: the encoder
// mutex is not reentrant, so opening a second encoder would deadlock the
// connection goroutine.
func writeListData(enc *imapwire.Encoder, data *imap.ListData, opts *imap.ListOptions, allowOldName bool) error {
	enc.Atom("*").SP().Atom("LIST").SP()
	enc.List(len(data.Attrs), func(i int) {
		enc.MailboxAttr(data.Attrs[i])
	})
	enc.SP()
	if data.Delim == 0 {
		enc.NIL()
	} else {
		enc.Quoted(string(data.Delim))
	}
	enc.SP().Mailbox(data.Mailbox)

	var ext []string
	// CHILDINFO: only when the client used the RECURSIVEMATCH selection option.
	//
	// RFC 5258 §3.4/§3.5.1: CHILDINFO is returned to inform the client that a
	// mailbox which itself does not match the selection criteria has children
	// that do.  This is only meaningful (and SHOULD NOT be sent otherwise) when
	// RECURSIVEMATCH was requested.
	//
	// Note: RETURN (CHILDREN) is a separate mechanism that requests
	// \HasChildren/\HasNoChildren mailbox attribute flags — it is unrelated to
	// the CHILDINFO extended data item.
	if data.ChildInfo != nil && opts != nil && opts.SelectRecursiveMatch {
		ext = append(ext, "CHILDINFO")
	}
	// OLDNAME: only in LIST-EXTENDED responses or the unsolicited RENAME
	// notification (allowOldName). Sending it in response to a plain LIST command
	// violates RFC 5258 §3.
	if data.OldName != "" && allowOldName {
		ext = append(ext, "OLDNAME")
	}

	if len(ext) > 0 {
		enc.SP().List(len(ext), func(i int) {
			name := ext[i]
			enc.Atom(name).SP()
			switch name {
			case "CHILDINFO":
				enc.Special('(')
				if data.ChildInfo.Subscribed {
					enc.Quoted("SUBSCRIBED")
				}
				enc.Special(')')
			case "OLDNAME":
				enc.Special('(').Mailbox(data.OldName).Special(')')
			default:
				panic(fmt.Errorf("imapserver: unknown LIST extended-item %v", name))
			}
		})
	}

	return enc.CRLF()
}

func (c *Conn) writeLSub(data *imap.ListData) error {
	enc := newResponseEncoder(c)
	defer enc.end()

	attrs := lsubAttrs(data)

	enc.Atom("*").SP().Atom("LSUB").SP()
	enc.List(len(attrs), func(i int) {
		enc.MailboxAttr(attrs[i])
	})
	enc.SP()
	if data.Delim == 0 {
		enc.NIL()
	} else {
		enc.Quoted(string(data.Delim))
	}
	enc.SP().Mailbox(data.Mailbox)
	return enc.CRLF()
}

// lsubAttrs maps a LIST (SUBSCRIBED RECURSIVEMATCH) result to the mailbox-list
// flags of an LSUB response (RFC 3501 §6.3.9). LSUB predates LIST-EXTENDED and
// has no CHILDINFO or \Subscribed/\NonExistent flags:
//
//   - A mailbox present only because it has subscribed children — i.e. it
//     carries CHILDINFO but is not itself subscribed — is reported \Noselect.
//     This is the "% wildcard returns the parent" case: "foo/bar" subscribed,
//     "foo" not, LSUB "" "%" MUST return foo flagged \Noselect.
//   - The LIST-EXTENDED-only \Subscribed and \NonExistent attributes are
//     dropped; LSUB conveys subscription by listing the name at all.
func lsubAttrs(data *imap.ListData) []imap.MailboxAttr {
	subscribed := false
	for _, a := range data.Attrs {
		if a == imap.MailboxAttrSubscribed {
			subscribed = true
			break
		}
	}

	if !subscribed && data.ChildInfo != nil {
		return []imap.MailboxAttr{imap.MailboxAttrNoSelect}
	}

	var attrs []imap.MailboxAttr
	for _, a := range data.Attrs {
		switch a {
		case imap.MailboxAttrSubscribed, imap.MailboxAttrNonExistent:
			// LIST-EXTENDED-only; no LSUB representation.
		default:
			attrs = append(attrs, a)
		}
	}
	return attrs
}

type listCommandSyntax struct {
	extended           bool
	patternList        bool
	nonEmptySelectOpts bool
	optionsComplete    bool
}

// checkCaps verifies that the connection advertises every capability required
// by the extended LIST syntax and options used on the command (RFC 5258 §3,
// RFC 6154 §2, RFC 5819 §2, RFC 9590 §3).
func (syntax listCommandSyntax) checkCaps(options *imap.ListOptions, caps imap.CapSet) error {
	specialUse := options.SelectSpecialUse || options.ReturnSpecialUse
	status := options.ReturnStatus != nil
	metadata := options.ReturnMetadata != nil

	if specialUse && !caps.Has(imap.CapSpecialUse) {
		return newClientBugError("SPECIAL-USE is not supported")
	}
	if status && !caps.Has(imap.CapListStatus) {
		return newClientBugError("LIST-STATUS is not supported")
	}
	if metadata && !caps.Has(imap.CapListMetadata) {
		return newClientBugError("LIST-METADATA is not supported")
	}

	anyStandaloneCap := caps.Has(imap.CapSpecialUse) || caps.Has(imap.CapListStatus) || caps.Has(imap.CapListMetadata)
	genericExtended := syntax.patternList ||
		(syntax.nonEmptySelectOpts && !caps.Has(imap.CapSpecialUse)) ||
		options.SelectSubscribed || options.SelectRemote ||
		options.SelectRecursiveMatch || options.ReturnSubscribed || options.ReturnChildren ||
		(syntax.extended && (!anyStandaloneCap || (syntax.optionsComplete && !specialUse && !status && !metadata)))
	if genericExtended && !caps.Has(imap.CapListExtended) {
		return newClientBugError("LIST-EXTENDED is not supported")
	}
	return nil
}

// readListCmd reads the arguments of LIST, retaining syntax that cannot be
// inferred from the resulting options or non-empty mailbox patterns alone.
func readListCmd(c *Conn, dec *imapwire.Decoder) (ref string, patterns []string, options *imap.ListOptions, syntax listCommandSyntax, err error) {
	options = &imap.ListOptions{}
	var (
		optErr             error
		hasSelectOpts      bool
		nonEmptySelectOpts bool
		hasPatterns        bool
		hasReturnOpts      bool
		optionsComplete    bool
		allMetadata        bool
	)
	defer func() {
		syntax.extended = hasSelectOpts || hasPatterns || hasReturnOpts
		syntax.patternList = hasPatterns
		syntax.nonEmptySelectOpts = nonEmptySelectOpts
		syntax.optionsComplete = optionsComplete
		err = preferBadError(optErr, err)
	}()

	if !dec.ExpectSP() {
		return "", nil, options, syntax, dec.Err()
	}

	hasSelectOpts, err = dec.List(func() error {
		nonEmptySelectOpts = true
		var selectOpt string
		if !dec.ExpectAString(&selectOpt) {
			return dec.Err()
		}
		switch imapwire.ToUpperASCII(selectOpt) {
		case "SUBSCRIBED":
			options.SelectSubscribed = true
		case "REMOTE":
			options.SelectRemote = true
		case "RECURSIVEMATCH":
			options.SelectRecursiveMatch = true
		case "SPECIAL-USE":
			options.SelectSpecialUse = true
		default:
			if optErr == nil {
				optErr = fmt.Errorf("in list-select-opts: %w", newClientBugError("Unknown LIST select option"))
			}
		}
		return nil
	})
	if err != nil {
		return "", nil, options, syntax, fmt.Errorf("in list-select-opts: %w", err)
	}
	if hasSelectOpts {
		if options.SelectRecursiveMatch && !options.SelectSubscribed && optErr == nil {
			optErr = newClientBugError("The LIST RECURSIVEMATCH select option requires SUBSCRIBED")
		}
		if !dec.ExpectSP() {
			return "", nil, options, syntax, dec.Err()
		}
	}

	if !dec.ExpectMailbox(&ref) || !dec.ExpectSP() {
		return "", nil, options, syntax, dec.Err()
	}

	// A list containing "" has an element, even though it is ignored
	// for matching. Only () is a syntax error.
	var sawPattern bool
	hasPatterns, err = dec.List(func() error {
		sawPattern = true
		pattern, err := readListMailbox(dec)
		if err == nil && pattern != "" {
			patterns = append(patterns, pattern)
		}
		return err
	})
	if err != nil {
		return "", nil, options, syntax, err
	} else if hasPatterns && !sawPattern {
		if optErr == nil {
			optErr = newClientBugError("LIST-EXTENDED requires a non-empty parenthesized pattern list")
		}
	} else if !hasPatterns {
		pattern, err := readListMailbox(dec)
		if err != nil {
			return "", nil, options, syntax, err
		}
		if pattern != "" {
			patterns = append(patterns, pattern)
		}
	}

	hasReturnOpts = dec.SP()
	if hasReturnOpts { // list-return-opts
		var atom string
		if !dec.ExpectAtom(&atom) || !dec.Expect(imapwire.EqualFoldASCII(atom, "RETURN"), "RETURN") || !dec.ExpectSP() {
			return "", nil, options, syntax, dec.Err()
		}

		err := dec.ExpectList(func() error {
			return readReturnOption(dec, options, &allMetadata, &optErr)
		})
		if err != nil {
			return "", nil, options, syntax, fmt.Errorf("in list-return-opts: %w", err)
		}
	}
	optionsComplete = true

	if !dec.ExpectCRLF() {
		return "", nil, options, syntax, dec.Err()
	}

	if optErr != nil {
		return "", nil, options, syntax, optErr
	}

	return ref, patterns, options, syntax, nil
}

func readListMailbox(dec *imapwire.Decoder) (string, error) {
	var mailbox string
	if !dec.String(&mailbox) {
		if !dec.Expect(dec.Func(&mailbox, isListChar), "list-char") {
			return "", dec.Err()
		}
	}

	// Same rule as Decoder.ExpectMailbox: in UTF-8 mode the pattern is taken
	// verbatim, since modified UTF-7 does not apply there and '&' is an
	// ordinary character.
	if dec.QuotedUTF8 {
		return mailbox, nil
	}
	pattern, err := utf7.Decode(mailbox)
	if err != nil {
		// The client's syntax, as in Decoder.ExpectMailbox.
		return "", &imapwire.DecoderExpectError{
			Message: fmt.Sprintf("invalid mailbox pattern: %v", err),
		}
	}
	return pattern, nil
}

func isListChar(ch byte) bool {
	switch ch {
	case '%', '*': // list-wildcards
		return true
	case ']': // resp-specials
		return true
	default:
		return imapwire.IsAtomChar(ch)
	}
}

func readReturnOption(dec *imapwire.Decoder, options *imap.ListOptions, allMetadata *bool, optErr *error) error {
	var name string
	if !dec.ExpectAtom(&name) {
		return dec.Err()
	}

	switch imapwire.ToUpperASCII(name) {
	case "SUBSCRIBED":
		options.ReturnSubscribed = true
	case "CHILDREN":
		options.ReturnChildren = true
	case "SPECIAL-USE":
		options.ReturnSpecialUse = true
	case "STATUS":
		if !dec.ExpectSP() {
			return dec.Err()
		}
		if options.ReturnStatus == nil {
			options.ReturnStatus = new(imap.StatusOptions)
		}
		// status-option = "STATUS" SP "(" status-att *(SP status-att) ")"
		// (RFC 5819 §4)
		return dec.ExpectNonEmptyList(func() error {
			return readStatusItem(dec, options.ReturnStatus, optErr)
		})
	case "METADATA":
		if options.ReturnMetadata == nil {
			options.ReturnMetadata = []string{}
		}
		if !dec.NextBytesFold(" (") {
			if err := dec.Err(); err != nil {
				return err
			}
			*allMetadata = true
			options.ReturnMetadata = []string{}
			return nil
		}
		if !dec.ExpectSP() {
			return dec.Err()
		}
		// "METADATA" SP "(" entry *(SP entry) ")" (RFC 9590 §5)
		return dec.ExpectNonEmptyList(func() error {
			var entry string
			if !dec.ExpectAString(&entry) {
				return dec.Err()
			}
			// Remember invalid names even if a later METADATA option replaces
			// this entry list. Report the error only after consuming CRLF and
			// any non-synchronizing literal data in the command.
			if *optErr == nil {
				if err := imap.ValidateMetadataEntry(entry); err != nil {
					*optErr = fmt.Errorf("in list-return-opts: %w", &imap.Error{
						Type: imap.StatusResponseTypeBad,
						Text: err.Error(),
					})
				}
			}
			if !*allMetadata && !slices.Contains(options.ReturnMetadata, entry) {
				options.ReturnMetadata = append(options.ReturnMetadata, entry)
			}
			return nil
		})
	default:
		if *optErr == nil {
			*optErr = fmt.Errorf("in list-return-opts: %w", newClientBugError("Unknown LIST RETURN options"))
		}
	}
	return nil
}

// ListWriter writes LIST responses.
type ListWriter struct {
	conn    *Conn
	options *imap.ListOptions
	lsub    bool
}

// WriteList writes a single LIST response for a mailbox.
func (w *ListWriter) WriteList(data *imap.ListData) error {
	if w.lsub {
		return w.conn.writeLSub(data)
	}

	if err := w.conn.writeList(data, w.options); err != nil {
		return err
	}
	if w.options.ReturnStatus != nil && data.Status != nil {
		if err := w.conn.writeStatus(data.Status, w.options.ReturnStatus); err != nil {
			return err
		}
	}
	if w.options.ReturnMetadata != nil {
		if sessionMeta, ok := w.conn.session.(SessionMetadata); ok {
			metaData, err := sessionMeta.GetMetadata(w.conn.ctx, data.Mailbox, w.options.ReturnMetadata, nil)
			if err == nil && metaData != nil {
				// Write metadata response even if entries is empty (per RFC 5524)
				// Empty map means metadata was queried but no entries matched
				if metaData.Entries != nil {
					if err := w.conn.writeMetadataResp(metaData.Mailbox, metaData.Entries); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// MatchList checks whether a reference and a pattern matches a mailbox.
func MatchList(name string, delim rune, reference, pattern string) bool {
	return internal.MatchList(name, delim, reference, pattern)
}
