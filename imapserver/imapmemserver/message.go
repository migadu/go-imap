package imapmemserver

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	gomessage "github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"
	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
	"github.com/migadu/go-imap/internal"
	"github.com/migadu/go-imap/internal/imapwire"
)

type message struct {
	// immutable
	uid    imap.UID
	buf    []byte
	t      time.Time
	header textproto.Header
	date   time.Time
	size   int64

	// mutable, protected by Mailbox.mutex
	flags  map[imap.Flag]struct{}
	modSeq uint64
}

// prepareBinary validates every requested binary part before flags or output
// change. Counting uses the same decoder without retaining the decoded body.
// The message bytes are immutable, so fetch can decode and write BINARY
// sections one at a time instead of retaining a full body for every partial.
func (msg *message) prepareBinary(options *imap.FetchOptions) ([]uint32, error) {
	for i, bs := range options.BinarySection {
		// Validation decodes the whole part, independent of the partial
		// offset and PEEK. Reuse it for consecutive slices of the same
		// immutable part without retaining any of its decoded bytes.
		if i > 0 && slices.Equal(bs.Part, options.BinarySection[i-1].Part) {
			continue
		}
		item := &imap.FetchItemBinarySectionSize{Part: bs.Part}
		if _, err := imapserver.DecodeBinarySectionSize(bytes.NewReader(msg.buf), item); err != nil {
			return nil, err
		}
	}

	var sizes []uint32
	if len(options.BinarySectionSize) > 0 {
		sizes = make([]uint32, len(options.BinarySectionSize))
		for i, bss := range options.BinarySectionSize {
			n, err := imapserver.DecodeBinarySectionSize(bytes.NewReader(msg.buf), bss)
			if err != nil {
				return nil, err
			}
			sizes[i] = n
		}
	}

	return sizes, nil
}

func (msg *message) fetch(ctx context.Context, w *imapserver.FetchResponseWriter, options *imap.FetchOptions, binarySizes []uint32) (err error) {
	// Close the response writer exactly once, even on an early error return.
	// CreateMessage holds the connection's encMutex until Close, so a fetch
	// that errored midway without closing would leak the mutex and wedge the
	// connection. That is tolerable on the command path (the connection is
	// torn down on error) but fatal on the NOTIFY pump path, where the
	// connection stays alive.
	defer func() {
		if closeErr := w.Close(); err == nil {
			err = closeErr
		}
	}()

	w.WriteUID(msg.uid)

	if options.Flags {
		w.WriteFlags(msg.flagList())
	}
	if options.InternalDate {
		w.WriteInternalDate(msg.t)
	}
	if options.RFC822Size {
		w.WriteRFC822Size(msg.size)
	}
	if options.Envelope {
		w.WriteEnvelope(msg.envelope())
	}
	if options.BodyStructure != nil {
		w.WriteBodyStructure(imapserver.ExtractBodyStructure(bytes.NewReader(msg.buf)))
	}
	if options.ModSeq {
		w.WriteModSeq(msg.modSeq)
	}
	if options.Preview != nil {
		text, available, err := msg.preview(ctx)
		if err != nil {
			return err
		}
		w.WritePreview(text, available)
	}

	for _, bs := range options.BodySection {
		buf := imapserver.ExtractBodySection(bytes.NewReader(msg.buf), bs)
		wc := w.WriteBodySection(bs, int64(len(buf)))
		_, writeErr := wc.Write(buf)
		closeErr := wc.Close()
		if writeErr != nil {
			return writeErr
		}
		if closeErr != nil {
			return closeErr
		}
	}

	// Retain only the current decoded part. Consecutive partials can
	// share its bytes while keeping their own offsets and literal types.
	var part []byte
	for i, bs := range options.BinarySection {
		if i == 0 || !slices.Equal(bs.Part, options.BinarySection[i-1].Part) {
			whole := &imap.FetchItemBinarySection{Part: bs.Part}
			part, err = imapserver.DecodeBinarySection(bytes.NewReader(msg.buf), whole)
			if err != nil {
				return err
			}
		}
		if err := w.WriteBinarySectionBytes(bs, internal.ExtractPartial(part, bs.Partial)); err != nil {
			return err
		}
	}

	for i, bss := range options.BinarySectionSize {
		w.WriteBinarySectionSize(bss, binarySizes[i])
	}

	// The deferred Close (see top) releases the encoder and returns its error.
	return nil
}

func (msg *message) envelope() *imap.Envelope {
	return imapserver.ExtractEnvelope(msg.header)
}

func (msg *message) flagList() []imap.Flag {
	var flags []imap.Flag
	for flag := range msg.flags {
		flags = append(flags, flag)
	}
	return flags
}

func (msg *message) store(mbox *Mailbox, store *imap.StoreFlags) bool {
	oldFlags := make(map[imap.Flag]struct{}, len(msg.flags))
	for k, v := range msg.flags {
		oldFlags[k] = v
	}

	switch store.Op {
	case imap.StoreFlagsSet:
		msg.flags = make(map[imap.Flag]struct{})
		fallthrough
	case imap.StoreFlagsAdd:
		for _, flag := range store.Flags {
			msg.flags[canonicalFlag(flag)] = struct{}{}
		}
	case imap.StoreFlagsDel:
		for _, flag := range store.Flags {
			delete(msg.flags, canonicalFlag(flag))
		}
	default:
		panic(fmt.Errorf("unknown STORE flag operation: %v", store.Op))
	}

	changed := false
	if len(oldFlags) != len(msg.flags) {
		changed = true
	} else {
		for k := range oldFlags {
			if _, ok := msg.flags[k]; !ok {
				changed = true
				break
			}
		}
		if !changed {
			for k := range msg.flags {
				if _, ok := oldFlags[k]; !ok {
					changed = true
					break
				}
			}
		}
	}

	if changed {
		mbox.highestModSeq++
		msg.modSeq = mbox.highestModSeq
	}
	return changed
}

func (msg *message) reader() (*gomessage.Entity, error) {
	r, err := readMIMEEntity(bytes.NewReader(msg.buf))
	if r == nil {
		r, _ = gomessage.New(gomessage.Header{}, bytes.NewReader(nil))
	}
	return r, err
}

func (msg *message) search(seqNum uint32, criteria *imap.SearchCriteria, now time.Time) bool {
	for _, seqSet := range criteria.SeqNum {
		if seqNum == 0 || !seqSet.Contains(seqNum) {
			return false
		}
	}
	for _, uidSet := range criteria.UID {
		if !uidSet.Contains(msg.uid) {
			return false
		}
	}
	if !matchDate(msg.t, criteria.Since, criteria.Before) {
		return false
	}
	if criteria.ModSeq != nil && msg.modSeq < criteria.ModSeq.ModSeq {
		return false
	}
	for _, flag := range criteria.Flag {
		if _, ok := msg.flags[canonicalFlag(flag)]; !ok {
			return false
		}
	}
	for _, flag := range criteria.NotFlag {
		if _, ok := msg.flags[canonicalFlag(flag)]; ok {
			return false
		}
	}

	if criteria.Larger != 0 && msg.size <= criteria.Larger {
		return false
	}
	if criteria.Smaller != 0 && msg.size >= criteria.Smaller {
		return false
	}
	if !matchWithin(msg.t, now, criteria.Younger, criteria.Older) {
		return false
	}

	header := mail.Header{Header: gomessage.Header{Header: msg.header}}

	for _, fieldCriteria := range criteria.Header {
		if !matchHeaderFields(header.FieldsByKey(fieldCriteria.Key), fieldCriteria.Value) {
			return false
		}
	}

	if !criteria.SentSince.IsZero() || !criteria.SentBefore.IsZero() {
		if msg.date.IsZero() {
			return false
		} else if !matchDate(msg.date, criteria.SentSince, criteria.SentBefore) {
			return false
		}
	}

	for _, text := range criteria.Text {
		ent, err := msg.reader()
		if !matchEntity(ent, err, text, true) {
			return false
		}
	}
	for _, body := range criteria.Body {
		ent, err := msg.reader()
		if !matchEntity(ent, err, body, false) {
			return false
		}
	}

	for _, not := range criteria.Not {
		if msg.search(seqNum, &not, now) {
			return false
		}
	}
	for _, or := range criteria.Or {
		if !msg.search(seqNum, &or[0], now) && !msg.search(seqNum, &or[1], now) {
			return false
		}
	}

	return true
}

func matchDate(t, since, before time.Time) bool {
	// We discard time zone information by setting it to UTC.
	// RFC 3501 explicitly requires zone unaware date comparison.
	t = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)

	if !since.IsZero() && t.Before(since) {
		return false
	}
	if !before.IsZero() && !t.Before(before) {
		return false
	}
	return true
}

// matchWithin implements the YOUNGER and OLDER search keys. RFC 5032 §2: the
// target time is the server's current time minus the interval, and the
// comparison with the internal date is exact to the second.
func matchWithin(t, now time.Time, younger, older uint32) bool {
	if younger == 0 && older == 0 {
		return true
	}
	t = t.Truncate(time.Second)
	now = now.Truncate(time.Second)
	if younger != 0 && t.Before(now.Add(-time.Duration(younger)*time.Second)) {
		return false
	}
	if older != 0 && t.After(now.Add(-time.Duration(older)*time.Second)) {
		return false
	}
	return true
}

func matchHeaderFields(fields gomessage.HeaderFields, pattern string) bool {
	if pattern == "" {
		return fields.Len() > 0
	}

	pattern = strings.ToLower(pattern)
	for fields.Next() {
		v, _ := fields.Text()
		if strings.Contains(strings.ToLower(v), pattern) {
			return true
		}
	}
	return false
}

func matchEntity(e *gomessage.Entity, partErr error, pattern string, includeHeader bool) bool {
	if pattern == "" {
		return true
	}

	if includeHeader && matchHeaderFields(e.Header.Fields(), pattern) {
		return true
	}

	t, ctParams, ctErr := e.Header.ContentType()
	if rawCT := e.Header.Get("Content-Type"); rawCT != "" {
		ctToken, ok := imapwire.MIMEHeadToken(rawCT)
		if !ok || !imapwire.IsMediaTypeToken(ctToken) || (ctErr != nil && t == rawCT) {
			return false
		}
		t = ctToken
	}

	if strings.HasPrefix(t, "multipart/") {
		if ctParams["boundary"] == "" {
			return false
		}
		mr := textproto.NewMultipartReader(e.Body, ctParams["boundary"])
		for {
			rawPart, err := mr.NextPart()
			if err == io.EOF {
				break
			} else if err != nil {
				return false
			}
			part, err := newMIMEEntity(gomessage.Header{Header: rawPart.Header}, rawPart)
			if err != nil && !isUnknownBodyCoding(err) {
				return false
			}

			if matchEntity(part, err, pattern, includeHeader) {
				return true
			}
		}

		return false
	} else {
		if ctErr != nil || partErr != nil || !imapwire.IsASCII(t) {
			return false
		}

		if !strings.HasPrefix(t, "text/") && !strings.HasPrefix(t, "message/") {
			return false
		}

		mech := imapwire.CTEMechanism(e.Header.Get("Content-Transfer-Encoding"))
		if !imapwire.IsASCII(mech) || strings.ContainsAny(mech, "()") {
			return false
		}
		if cs, ok := ctParams["charset"]; ok && !imapwire.IsASCII(cs) {
			return false
		}

		buf, err := io.ReadAll(e.Body)
		if err != nil {
			return false
		}

		return bytes.Contains(bytes.ToLower(buf), bytes.ToLower([]byte(pattern)))
	}
}

func canonicalFlag(flag imap.Flag) imap.Flag {
	return imap.Flag(imapwire.ToLowerASCII(string(flag)))
}
