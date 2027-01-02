package imapmemserver

import (
	"bufio"
	"bytes"
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	gomessage "github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"
	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
)

// Mailbox is an in-memory mailbox.
//
// The same mailbox can be shared between multiple connections and multiple
// users.
type Mailbox struct {
	tracker     *imapserver.MailboxTracker
	uidValidity uint32

	// notify broadcasts message change events to the owning user's NOTIFY
	// watchers (nil when the mailbox is not attached to a user). Set once at
	// creation, before the mailbox is shared.
	notify func(memNotifyEvent)

	mutex         sync.Mutex
	name          string
	subscribed    bool
	specialUse    []imap.MailboxAttr
	l             []*message
	uidNext       imap.UID
	highestModSeq uint64
	expunged      []expungedMessage
	metadata      map[string]*[]byte
	acl           map[imap.RightsIdentifier]imap.RightSet
}

// notifyEventLocked broadcasts a message event for this mailbox to the
// owning user's NOTIFY watchers. The mailbox mutex must be held by the
// caller (the name is read under it); the broadcast itself never blocks.
func (mbox *Mailbox) notifyEventLocked(kind memNotifyEventKind) {
	if mbox.notify == nil {
		return
	}
	mbox.notify(memNotifyEvent{kind: kind, mailbox: mbox.name, mbox: mbox})
}

// notifyEvent is notifyEventLocked for callers that do not hold the mailbox
// mutex.
func (mbox *Mailbox) notifyEvent(kind memNotifyEventKind) {
	if mbox.notify == nil {
		return
	}
	mbox.mutex.Lock()
	name := mbox.name
	mbox.mutex.Unlock()
	mbox.notify(memNotifyEvent{kind: kind, mailbox: name, mbox: mbox})
}

type expungedMessage struct {
	uid    imap.UID
	modSeq uint64
}

// NewMailbox creates a new mailbox.
func NewMailbox(name string, uidValidity uint32) *Mailbox {
	return &Mailbox{
		tracker:       imapserver.NewMailboxTracker(0),
		uidValidity:   uidValidity,
		name:          name,
		uidNext:       1,
		highestModSeq: 1,
		metadata:      make(map[string]*[]byte),
		acl:           make(map[imap.RightsIdentifier]imap.RightSet),
	}
}

func (mbox *Mailbox) list(options *imap.ListOptions) *imap.ListData {
	mbox.mutex.Lock()
	defer mbox.mutex.Unlock()

	if options.SelectSubscribed && !mbox.subscribed {
		return nil
	}
	if options.SelectSpecialUse && len(mbox.specialUse) == 0 {
		return nil
	}

	data := imap.ListData{
		Mailbox: mbox.name,
		Delim:   mailboxDelim,
	}
	if mbox.subscribed {
		data.Attrs = append(data.Attrs, imap.MailboxAttrSubscribed)
	}
	if (options.ReturnSpecialUse || options.SelectSpecialUse) && len(mbox.specialUse) > 0 {
		data.Attrs = append(data.Attrs, mbox.specialUse...)
	}
	if options.ReturnStatus != nil {
		data.Status = mbox.statusDataLocked(options.ReturnStatus)
	}
	return &data
}

// StatusData returns data for the STATUS command.
func (mbox *Mailbox) StatusData(options *imap.StatusOptions) *imap.StatusData {
	mbox.mutex.Lock()
	defer mbox.mutex.Unlock()
	return mbox.statusDataLocked(options)
}

func (mbox *Mailbox) statusDataLocked(options *imap.StatusOptions) *imap.StatusData {
	data := imap.StatusData{Mailbox: mbox.name}
	if options.NumMessages {
		num := uint32(len(mbox.l))
		data.NumMessages = &num
	}
	if options.UIDNext {
		data.UIDNext = mbox.uidNext
	}
	if options.UIDValidity {
		data.UIDValidity = mbox.uidValidity
	}
	if options.NumUnseen {
		num := uint32(len(mbox.l)) - mbox.countByFlagLocked(imap.FlagSeen)
		data.NumUnseen = &num
	}
	if options.NumDeleted {
		num := mbox.countByFlagLocked(imap.FlagDeleted)
		data.NumDeleted = &num
	}
	if options.Size {
		size := mbox.sizeLocked()
		data.Size = &size
	}
	if options.DeletedStorage {
		// RFC 9208 §4.1.4 allows the sum of the RFC822.SIZE of the messages
		// flagged \Deleted.
		size := mbox.deletedSizeLocked()
		data.DeletedStorage = &size
	}
	if options.HighestModSeq {
		data.HighestModSeq = mbox.highestModSeq
	}
	if options.NumRecent {
		num := uint32(0)
		data.NumRecent = &num
	}
	return &data
}

func (mbox *Mailbox) countByFlagLocked(flag imap.Flag) uint32 {
	var n uint32
	for _, msg := range mbox.l {
		if _, ok := msg.flags[canonicalFlag(flag)]; ok {
			n++
		}
	}
	return n
}

func (mbox *Mailbox) deletedSizeLocked() int64 {
	var size int64
	for _, msg := range mbox.l {
		if _, ok := msg.flags[canonicalFlag(imap.FlagDeleted)]; ok {
			size += msg.size
		}
	}
	return size
}

func (mbox *Mailbox) sizeLocked() int64 {
	var size int64
	for _, msg := range mbox.l {
		size += msg.size
	}
	return size
}

func (mbox *Mailbox) appendLiteral(r imap.LiteralReader, options *imap.AppendOptions) (*imap.AppendData, error) {
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(r); err != nil {
		return nil, err
	}
	return mbox.appendBytes(buf.Bytes(), options), nil
}

func (mbox *Mailbox) copyMsg(msg *message) *imap.AppendData {
	return mbox.appendBytes(msg.buf, &imap.AppendOptions{
		Time:  msg.t,
		Flags: msg.flagList(),
	})
}

func (mbox *Mailbox) appendBytes(buf []byte, options *imap.AppendOptions) *imap.AppendData {
	br := bufio.NewReader(bytes.NewReader(buf))
	// We can ignore the error, because even on error ReadHeader returns
	// the headers successfully parsed so far.
	hdr, _ := textproto.ReadHeader(br)
	mailHdr := mail.Header{Header: gomessage.Header{Header: hdr}}
	date, _ := mailHdr.Date()

	msg := &message{
		flags:  make(map[imap.Flag]struct{}),
		buf:    buf,
		header: hdr,
		date:   date,
		size:   int64(len(buf)),
	}

	if options.Time.IsZero() {
		msg.t = time.Now()
	} else {
		msg.t = options.Time
	}

	for _, flag := range options.Flags {
		msg.flags[canonicalFlag(flag)] = struct{}{}
	}

	mbox.mutex.Lock()
	defer mbox.mutex.Unlock()

	msg.uid = mbox.uidNext
	mbox.uidNext++

	mbox.highestModSeq++
	msg.modSeq = mbox.highestModSeq

	mbox.l = append(mbox.l, msg)
	mbox.tracker.QueueNumMessages(uint32(len(mbox.l)))
	mbox.notifyEventLocked(evMessageNew)

	return &imap.AppendData{
		UIDValidity: mbox.uidValidity,
		UID:         msg.uid,
	}
}

func (mbox *Mailbox) rename(newName string) {
	mbox.mutex.Lock()
	mbox.name = newName
	mbox.mutex.Unlock()
}

// moveAll moves the contents of INBOX to a new, still private mailbox.
func (mbox *Mailbox) moveAll(dest *Mailbox) {
	mbox.mutex.Lock()
	defer mbox.mutex.Unlock()

	if len(mbox.l) == 0 {
		return
	}
	expunged := make(map[*message]struct{}, len(mbox.l))
	for _, msg := range mbox.l {
		dest.copyMsg(msg)
		expunged[msg] = struct{}{}
	}
	mbox.expungeLocked(expunged)
	mbox.l = nil
}

// SetSubscribed changes the subscription state of this mailbox.
func (mbox *Mailbox) SetSubscribed(subscribed bool) {
	mbox.mutex.Lock()
	mbox.subscribed = subscribed
	mbox.mutex.Unlock()
}

func (mbox *Mailbox) selectDataLocked() *imap.SelectData {
	flags := mbox.flagsLocked()

	permanentFlags := make([]imap.Flag, len(flags))
	copy(permanentFlags, flags)
	permanentFlags = append(permanentFlags, imap.FlagWildcard)

	// TODO: skip if IMAP4rev1 is disabled by the server, or IMAP4rev2 is
	// enabled by the client
	firstUnseenSeqNum := mbox.firstUnseenSeqNumLocked()

	return &imap.SelectData{
		Flags:             flags,
		PermanentFlags:    permanentFlags,
		NumMessages:       uint32(len(mbox.l)),
		FirstUnseenSeqNum: firstUnseenSeqNum,
		UIDNext:           mbox.uidNext,
		UIDValidity:       mbox.uidValidity,
		HighestModSeq:     mbox.highestModSeq,
	}
}

func (mbox *Mailbox) firstUnseenSeqNumLocked() uint32 {
	for i, msg := range mbox.l {
		seqNum := uint32(i) + 1
		if _, ok := msg.flags[canonicalFlag(imap.FlagSeen)]; !ok {
			return seqNum
		}
	}
	return 0
}

// systemFlags are the flags every mailbox supports. The wildcard permanent flag
// only covers new keywords, so these are listed even when no message has them.
var systemFlags = []imap.Flag{
	imap.FlagSeen,
	imap.FlagAnswered,
	imap.FlagFlagged,
	imap.FlagDeleted,
	imap.FlagDraft,
}

func (mbox *Mailbox) flagsLocked() []imap.Flag {
	m := make(map[imap.Flag]struct{})
	for _, flag := range systemFlags {
		// Messages store canonical flags too, so a used one is not repeated.
		m[canonicalFlag(flag)] = struct{}{}
	}
	for _, msg := range mbox.l {
		for flag := range msg.flags {
			m[flag] = struct{}{}
		}
	}

	var l []imap.Flag
	for flag := range m {
		l = append(l, flag)
	}

	sort.Slice(l, func(i, j int) bool {
		return l[i] < l[j]
	})

	return l
}

// Expunge resolves the saved search in this session. The pointer is non-nil
// even for an empty result: nil would expunge every deleted message.
func (mbox *MailboxView) Expunge(ctx context.Context, w *imapserver.ExpungeWriter, uids *imap.UIDSet) error {
	if uids != nil && imap.IsSearchRes(*uids) {
		uids = &mbox.searchRes // read under the mailbox lock below
	}
	return mbox.Mailbox.Expunge(ctx, w, uids)
}

func (mbox *Mailbox) Expunge(ctx context.Context, w *imapserver.ExpungeWriter, uids *imap.UIDSet) error {
	mbox.mutex.Lock()
	defer mbox.mutex.Unlock()

	var targets imap.UIDSet
	if uids != nil {
		targets = mbox.staticUIDSet(*uids)
	}
	expunged := make(map[*message]struct{})
	for _, msg := range mbox.l {
		if uids != nil && !targets.Contains(msg.uid) {
			continue
		}
		if _, ok := msg.flags[canonicalFlag(imap.FlagDeleted)]; ok {
			expunged[msg] = struct{}{}
		}
	}
	if len(expunged) > 0 {
		mbox.expungeLocked(expunged)
	}
	return nil
}

func (mbox *Mailbox) expungeLocked(expunged map[*message]struct{}) (seqNums []uint32) {
	mbox.highestModSeq++
	expungeModSeq := mbox.highestModSeq

	n := 0
	for i := 0; i < len(mbox.l); i++ {
		msg := mbox.l[i]
		if _, ok := expunged[msg]; ok {
			seqNum := uint32(i) + 1
			seqNums = append(seqNums, seqNum)
			// Each queued EXPUNGE shifts later sequence numbers down.
			// Only the n surviving messages still precede this one.
			mbox.tracker.QueueExpunge(uint32(n)+1, msg.uid)
			mbox.expunged = append(mbox.expunged, expungedMessage{uid: msg.uid, modSeq: expungeModSeq})
		} else {
			mbox.l[n] = msg
			n++
		}
	}
	mbox.l = mbox.l[:n]
	if len(seqNums) > 0 {
		mbox.notifyEventLocked(evMessageExpunge)
	}
	return seqNums
}

// NewView creates a new view into this mailbox.
//
// Callers must call MailboxView.Close once they are done with the mailbox view.
func (mbox *Mailbox) NewView() *MailboxView {
	return &MailboxView{
		Mailbox: mbox,
		tracker: mbox.tracker.NewSession(),
	}
}

// A MailboxView is a view into a mailbox.
//
// Each view has its own queue of pending unilateral updates.
//
// Once the mailbox view is no longer used, Close must be called.
//
// Typically, a new MailboxView is created for each IMAP connection in the
// selected state.
type MailboxView struct {
	*Mailbox
	tracker   *imapserver.SessionTracker
	searchRes imap.UIDSet
}

// Close releases the resources allocated for the mailbox view.
func (mbox *MailboxView) Close() {
	mbox.tracker.Close()
}

func (mbox *MailboxView) selectData(options *imap.SelectOptions) (*imap.SelectData, error) {
	mbox.mutex.Lock()
	defer mbox.mutex.Unlock()

	data := mbox.selectDataLocked()

	if options.QResync != nil && mbox.uidValidity == options.QResync.UIDValidity {
		var vanished imap.UIDSet
		for _, expunged := range mbox.expunged {
			if expunged.modSeq > options.QResync.ModSeq {
				vanished.AddNum(expunged.uid)
			}
		}
		data.Vanished = vanished

		var modified []imap.SelectModifiedData
		for i, msg := range mbox.l {
			if msg.modSeq > options.QResync.ModSeq {
				seqNum := mbox.tracker.EncodeSeqNum(uint32(i + 1))
				if seqNum == 0 {
					continue // message has been expunged in this session
				}
				modified = append(modified, imap.SelectModifiedData{
					SeqNum: seqNum,
					UID:    msg.uid,
					Flags:  msg.flagList(),
					ModSeq: msg.modSeq,
				})
			}
		}
		data.Modified = modified
	}

	return data, nil
}

func (mbox *MailboxView) Fetch(ctx context.Context, w *imapserver.FetchWriter, numSet imap.NumSet, options *imap.FetchOptions) error {
	markSeen := false
	for _, bs := range options.BodySection {
		if !bs.Peek {
			markSeen = true
			break
		}
	}
	for _, bs := range options.BinarySection {
		if !bs.Peek {
			markSeen = true
			break
		}
	}

	var err error
	var flagsChanged bool
	mbox.forEach(numSet, func(seqNum uint32, msg *message) {
		if err != nil {
			return
		}

		if options.ChangedSince > 0 && msg.modSeq <= options.ChangedSince {
			return
		}

		// The session has not been told about this message yet: it arrived
		// after the poll preceding UID FETCH, or NOTIFY holds back its EXISTS.
		// It has no sequence number, so it does not exist for this command, and
		// \Seen must not be set on it either.
		encSeqNum := mbox.tracker.EncodeSeqNum(seqNum)
		if encSeqNum == 0 {
			return
		}

		binarySizes, decodeErr := msg.prepareBinary(options)
		if decodeErr != nil {
			err = decodeErr
			return
		}

		msgOptions := options
		if _, seen := msg.flags[canonicalFlag(imap.FlagSeen)]; markSeen && !seen {
			msg.flags[canonicalFlag(imap.FlagSeen)] = struct{}{}
			mbox.highestModSeq++
			msg.modSeq = mbox.highestModSeq
			flagsChanged = true
			// This session gets the update as well, although the response below
			// already has it: an older change to the same message may still be
			// queued, and the last one the client sees must be the latest.
			mbox.Mailbox.tracker.QueueMessageFlags(seqNum, msg.uid, msg.flagList(), msg.modSeq, nil)

			// The change is a result of this command, so report it in the
			// response, which NOTIFY does not filter (RFC 9051 §6.4.5, RFC 7162
			// §3.2.4). WriteModSeq drops MODSEQ for clients unaware of it.
			withFlags := *options
			withFlags.Flags = true
			withFlags.ModSeq = true
			msgOptions = &withFlags
		}

		respWriter := w.CreateMessage(encSeqNum)
		err = msg.fetch(ctx, respWriter, msgOptions, binarySizes)
	})
	if flagsChanged {
		mbox.Mailbox.notifyEvent(evFlagChange)
	}
	return err
}

func (mbox *MailboxView) Search(ctx context.Context, numKind imapserver.NumKind, criteria *imap.SearchCriteria, options *imap.SearchOptions) (*imap.SearchData, error) {
	mbox.mutex.Lock()
	defer mbox.mutex.Unlock()

	resolved := mbox.staticSearchCriteria(*criteria)
	// All messages and nested keys in this command use the same WITHIN
	// reference time, even if evaluating the search crosses a second.
	now := time.Now()

	var (
		data   imap.SearchData
		seqSet imap.SeqSet
		uidSet imap.UIDSet
		// Mod-sequences of all matches, and of the MIN and MAX messages.
		allModSeq, minModSeq, maxModSeq uint64
		// SAVE stores UIDs even when MIN and MAX are sequence numbers.
		minUID, maxUID imap.UID
	)
	for i, msg := range mbox.l {
		seqNum := mbox.tracker.EncodeSeqNum(uint32(i) + 1)

		if !msg.search(seqNum, &resolved, now) {
			continue
		}

		// Always populate the UID set, since it may be saved later for SEARCHRES
		uidSet.AddNum(msg.uid)

		var num uint32
		switch numKind {
		case imapserver.NumKindSeq:
			if seqNum == 0 {
				continue
			}
			seqSet.AddNum(seqNum)
			num = seqNum
		case imapserver.NumKindUID:
			num = uint32(msg.uid)
		}
		if data.Min == 0 || num < data.Min {
			data.Min, minModSeq, minUID = num, msg.modSeq, msg.uid
		}
		if data.Max == 0 || num > data.Max {
			data.Max, maxModSeq, maxUID = num, msg.modSeq, msg.uid
		}
		allModSeq = max(allModSeq, msg.modSeq)
		data.Count++
	}

	switch numKind {
	case imapserver.NumKindSeq:
		data.All = seqSet
	case imapserver.NumKindUID:
		data.All = uidSet
	}

	// RFC 7162 §3.1.5: the highest mod-sequence of the messages returned, not
	// of the mailbox. RFC 4731 §3.2 narrows it for MIN and MAX without ALL or
	// COUNT.
	if options.ReturnAll || options.ReturnCount || !(options.ReturnMin || options.ReturnMax) {
		data.ModSeq = allModSeq
	} else {
		if options.ReturnMin {
			data.ModSeq = minModSeq
		}
		if options.ReturnMax {
			data.ModSeq = max(data.ModSeq, maxModSeq)
		}
	}
	if options.ReturnSave {
		// RFC 5182 §2.4 / RFC 9051 §6.4.4.1: MIN/MAX without ALL or
		// COUNT saves only those endpoint messages; otherwise save all
		// matches. Keep actual UIDs so "$" works in either number space.
		if options.ReturnAll || options.ReturnCount || !(options.ReturnMin || options.ReturnMax) {
			mbox.searchRes = uidSet
		} else {
			var saved imap.UIDSet
			if options.ReturnMin && minUID != 0 {
				saved.AddNum(minUID)
			}
			if options.ReturnMax && maxUID != 0 {
				saved.AddNum(maxUID)
			}
			mbox.searchRes = saved
		}
	}

	return &data, nil
}

// ResetSearchRes empties the SEARCHRES variable "$".
func (mbox *MailboxView) ResetSearchRes() {
	mbox.mutex.Lock()
	defer mbox.mutex.Unlock()

	mbox.searchRes = nil
}

func (mbox *MailboxView) Sort(ctx context.Context, kind imapserver.NumKind, sortCriteria []imap.SortCriterion, charset string, searchCriteria *imap.SearchCriteria, options *imap.SortOptions) (*imap.SortData, error) {
	mbox.mutex.Lock()
	defer mbox.mutex.Unlock()

	resolved := mbox.staticSearchCriteria(*searchCriteria)
	now := time.Now()

	// 1. Search for messages
	var matchingMsgs []*message
	for i, msg := range mbox.l {
		seqNum := mbox.tracker.EncodeSeqNum(uint32(i) + 1)
		if msg.search(seqNum, &resolved, now) {
			matchingMsgs = append(matchingMsgs, msg)
		}
	}

	// 2. Sort the messages
	sorter := &memSort{
		criteria: sortCriteria,
		msgs:     matchingMsgs,
		mbox:     mbox,
	}
	sort.Sort(sorter)

	// 3. Collect the results
	var uidToSeq map[imap.UID]uint32
	if kind != imapserver.NumKindUID {
		uidToSeq = make(map[imap.UID]uint32, len(mbox.l))
		for i, m := range mbox.l {
			// Create a map from UID to current sequence number
			uidToSeq[m.uid] = mbox.tracker.EncodeSeqNum(uint32(i) + 1)
		}
	}

	var (
		data    imap.SortData
		modSeqs []uint64 // of the messages in data.All, in the same order
	)
	for _, msg := range sorter.msgs {
		if kind == imapserver.NumKindUID {
			data.All = append(data.All, uint32(msg.uid))
		} else {
			seqNum, ok := uidToSeq[msg.uid]
			if !ok || seqNum == 0 {
				continue
			}
			data.All = append(data.All, seqNum)
		}
		modSeqs = append(modSeqs, msg.modSeq)
	}

	// 4. Calculate MIN, MAX, COUNT for ESORT
	data.Count = uint32(len(data.All))
	if n := len(data.All); n > 0 {
		// RFC 5267 §3.1: MIN and MAX are the lowest and highest *sorted*
		// messages, the first and last in sort order.
		data.Min, data.Max = data.All[0], data.All[n-1]

		// RFC 4731 §3.2 (RFC 7162 §3.1.10 for SORT): MODSEQ covers only the
		// messages the response returns. No return option means ALL, as in
		// Search.
		if options == nil || options.ReturnAll || options.ReturnCount || !(options.ReturnMin || options.ReturnMax) {
			data.ModSeq = slices.Max(modSeqs)
		} else {
			if options.ReturnMin {
				data.ModSeq = modSeqs[0]
			}
			if options.ReturnMax {
				data.ModSeq = max(data.ModSeq, modSeqs[n-1])
			}
		}
	}

	return &data, nil
}

type memSort struct {
	criteria []imap.SortCriterion
	msgs     []*message
	mbox     *MailboxView
}

func (ms *memSort) Len() int {
	return len(ms.msgs)
}

func (ms *memSort) Swap(i, j int) {
	ms.msgs[i], ms.msgs[j] = ms.msgs[j], ms.msgs[i]
}

func (ms *memSort) Less(i, j int) bool {
	msgI, msgJ := ms.msgs[i], ms.msgs[j]
	for _, c := range ms.criteria {
		var cmp int
		switch c.Key {
		case imap.SortKeyArrival:
			cmp = msgI.t.Compare(msgJ.t)
		case imap.SortKeyCc:
			cmp = strings.Compare(msgI.header.Get("Cc"), msgJ.header.Get("Cc"))
		case imap.SortKeyDate:
			cmp = msgI.date.Compare(msgJ.date)
		case imap.SortKeyDisplayFrom:
			hI := mail.Header{Header: gomessage.Header{Header: msgI.header}}
			hJ := mail.Header{Header: gomessage.Header{Header: msgJ.header}}
			var valI, valJ string
			if addrs, err := hI.AddressList("From"); err == nil && len(addrs) > 0 {
				if addrs[0].Name != "" {
					valI = addrs[0].Name
				} else {
					valI = addrs[0].Address
				}
			}
			if addrs, err := hJ.AddressList("From"); err == nil && len(addrs) > 0 {
				if addrs[0].Name != "" {
					valJ = addrs[0].Name
				} else {
					valJ = addrs[0].Address
				}
			}
			cmp = strings.Compare(valI, valJ)
		case imap.SortKeyDisplayTo:
			hI := mail.Header{Header: gomessage.Header{Header: msgI.header}}
			hJ := mail.Header{Header: gomessage.Header{Header: msgJ.header}}
			var valI, valJ string
			if addrs, err := hI.AddressList("To"); err == nil && len(addrs) > 0 {
				if addrs[0].Name != "" {
					valI = addrs[0].Name
				} else {
					valI = addrs[0].Address
				}
			}
			if addrs, err := hJ.AddressList("To"); err == nil && len(addrs) > 0 {
				if addrs[0].Name != "" {
					valJ = addrs[0].Name
				} else {
					valJ = addrs[0].Address
				}
			}
			cmp = strings.Compare(valI, valJ)
		case imap.SortKeyFrom:
			hI := mail.Header{Header: gomessage.Header{Header: msgI.header}}
			hJ := mail.Header{Header: gomessage.Header{Header: msgJ.header}}
			var valI, valJ string
			if addrs, err := hI.AddressList("From"); err == nil && len(addrs) > 0 {
				valI = addrs[0].Address
			}
			if addrs, err := hJ.AddressList("From"); err == nil && len(addrs) > 0 {
				valJ = addrs[0].Address
			}
			cmp = strings.Compare(valI, valJ)
		case imap.SortKeySize:
			if msgI.size < msgJ.size {
				cmp = -1
			} else if msgI.size > msgJ.size {
				cmp = 1
			}
		case imap.SortKeySubject:
			hI := mail.Header{Header: gomessage.Header{Header: msgI.header}}
			hJ := mail.Header{Header: gomessage.Header{Header: msgJ.header}}
			subjI, _ := hI.Subject()
			subjJ, _ := hJ.Subject()
			cmp = strings.Compare(subjI, subjJ)
		case imap.SortKeyTo:
			cmp = strings.Compare(msgI.header.Get("To"), msgJ.header.Get("To"))
		}
		if cmp != 0 {
			if c.Reverse {
				return cmp > 0
			}
			return cmp < 0
		}
	}

	return msgI.uid < msgJ.uid // Tie-breaker
}

// MULTISEARCH reuses the original criteria for each mailbox. Resolve only
// the number sets, copying the branches that can contain them.
func (mbox *MailboxView) staticSearchCriteria(criteria imap.SearchCriteria) imap.SearchCriteria {
	criteria.UID = slices.Clone(criteria.UID)
	criteria.Not = slices.Clone(criteria.Not)
	criteria.Or = slices.Clone(criteria.Or)
	seqNums := make([]imap.SeqSet, 0, len(criteria.SeqNum))
	for _, seqSet := range criteria.SeqNum {
		numSet := mbox.staticNumSet(seqSet)
		switch numSet := numSet.(type) {
		case imap.SeqSet:
			seqNums = append(seqNums, numSet)
		case imap.UIDSet: // can happen with SEARCHRES
			criteria.UID = append(criteria.UID, numSet)
		}
	}
	criteria.SeqNum = seqNums

	for i, uidSet := range criteria.UID {
		criteria.UID[i] = mbox.staticNumSet(uidSet).(imap.UIDSet)
	}

	for i := range criteria.Not {
		criteria.Not[i] = mbox.staticSearchCriteria(criteria.Not[i])
	}
	for i := range criteria.Or {
		for j := range criteria.Or[i] {
			criteria.Or[i][j] = mbox.staticSearchCriteria(criteria.Or[i][j])
		}
	}
	return criteria
}

type modifiedMessageData struct {
	// encSeqNum is the sequence number as this session sees it, encoded while
	// mbox.mutex is held so a concurrent expunge cannot shift it afterwards.
	encSeqNum uint32
	uid       imap.UID
	flags     []imap.Flag
	modSeq    uint64
}

// writeStoreFetchResponse writes the untagged FETCH response for one message a
// STORE changed. For a .SILENT conditional store the response carries only UID
// and MODSEQ (RFC 7162 §3.1.3): the client asked not to be told the flags, but
// must still receive the new modification sequence.
func writeStoreFetchResponse(w *imapserver.FetchWriter, mod modifiedMessageData, silent bool) error {
	respWriter := w.CreateMessage(mod.encSeqNum)
	respWriter.WriteUID(mod.uid)
	if !silent {
		respWriter.WriteFlags(mod.flags)
	}
	respWriter.WriteModSeq(mod.modSeq)
	return respWriter.Close()
}

func (mbox *MailboxView) Store(ctx context.Context, w *imapserver.FetchWriter, numSet imap.NumSet, flags *imap.StoreFlags, options *imap.StoreOptions) error {
	// RFC 7162 §3.1.3: an absent UNCHANGEDSINCE modifier means an
	// unconditional store, while an explicit "UNCHANGEDSINCE 0" is the
	// always-fail probe, which must fail for every message that carries a
	// modification sequence. Conditional folds presence and value into the one
	// correct check.
	conditional := options.Conditional()

	// The MODIFIED response code (RFC 7162 §3.1.3) is expressed in the number
	// space of the command: UIDs for UID STORE, sequence numbers for STORE.
	// The Go type of numSet decides — except for the SEARCHRES marker "$",
	// which decodes as a UIDSet regardless of the command's number space, so
	// there only StoreOptions.UIDStore can tell the two commands apart.
	uidSpace := false
	if _, isUID := numSet.(imap.UIDSet); isUID {
		uidSpace = !imap.IsSearchRes(numSet) || (options != nil && options.UIDStore)
	}

	var (
		modified   []modifiedMessageData
		failedUIDs imap.UIDSet
		failedSeqs imap.SeqSet
		// changedAny drives the NOTIFY FlagChange event (RFC 5465 §5.1).
		changedAny bool
	)
	mbox.forEach(numSet, func(seqNum uint32, msg *message) {
		if conditional && msg.modSeq > options.UnchangedSince {
			// Build the MODIFIED set here, inside the callback: forEach holds
			// mbox.mutex, so the session tracker cannot pick up a concurrent
			// expunge between selecting the failed message and encoding its
			// sequence number — encoding later would let the two disagree.
			if uidSpace {
				failedUIDs.AddNum(msg.uid)
			} else if encSeqNum := mbox.tracker.EncodeSeqNum(seqNum); encSeqNum != 0 {
				// Report sequence numbers as this session sees them. A message
				// the session has not been told about yet has no client-side
				// sequence number (EncodeSeqNum returns 0), and 0 would encode
				// as "*", so such a message is left out instead.
				failedSeqs.AddNum(encSeqNum)
			}
			return
		}

		if changed := msg.store(mbox.Mailbox, flags); changed {
			changedAny = true
			flagList := msg.flagList()
			mbox.Mailbox.tracker.QueueMessageFlags(seqNum, msg.uid, flagList, msg.modSeq, mbox.tracker)

			// A conditional store must report the new modification sequence
			// even with .SILENT (RFC 7162 §3.1.3); a plain .SILENT store stays
			// silent. Skip messages this session has not been told about yet
			// (EncodeSeqNum returns 0): a zero sequence number is not
			// representable in an untagged FETCH response.
			if !flags.Silent || conditional {
				if encSeqNum := mbox.tracker.EncodeSeqNum(seqNum); encSeqNum != 0 {
					modified = append(modified, modifiedMessageData{
						encSeqNum: encSeqNum,
						uid:       msg.uid,
						flags:     flagList,
						modSeq:    msg.modSeq,
					})
				}
			}
		}
	})
	if changedAny {
		mbox.Mailbox.notifyEvent(evFlagChange)
	}

	for _, mod := range modified {
		if err := writeStoreFetchResponse(w, mod, flags.Silent); err != nil {
			return err
		}
	}

	// The untagged FETCH responses above cover the messages that were stored;
	// the ones that failed the precondition are reported on the tagged
	// completion line (RFC 7162 §3.1.3).
	var failed imap.NumSet = failedSeqs
	if uidSpace {
		failed = failedUIDs
	}
	if code := imap.ModifiedResponseCode(failed); code != "" {
		return &imap.Error{
			Type: imap.StatusResponseTypeOK,
			Code: code,
			Text: "Conditional STORE failed for some messages",
		}
	}

	return nil
}

func (mbox *MailboxView) Poll(ctx context.Context, w *imapserver.UpdateWriter, allowExpunge bool) error {
	return mbox.tracker.Poll(w, allowExpunge)
}

func (mbox *MailboxView) Idle(ctx context.Context, w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	return mbox.tracker.Idle(w, stop)
}

func (mbox *MailboxView) forEach(numSet imap.NumSet, f func(seqNum uint32, msg *message)) {
	mbox.mutex.Lock()
	defer mbox.mutex.Unlock()
	mbox.forEachLocked(numSet, f)
}

func (mbox *MailboxView) forEachLocked(numSet imap.NumSet, f func(seqNum uint32, msg *message)) {
	// TODO: optimize

	numSet = mbox.staticNumSet(numSet)

	for i, msg := range mbox.l {
		seqNum := uint32(i) + 1

		var contains bool
		switch numSet := numSet.(type) {
		case imap.SeqSet:
			seqNum := mbox.tracker.EncodeSeqNum(seqNum)
			contains = seqNum != 0 && numSet.Contains(seqNum)
		case imap.UIDSet:
			contains = numSet.Contains(msg.uid)
		}
		if !contains {
			continue
		}

		f(seqNum, msg)
	}
}

// staticNumSet converts a dynamic sequence set into a static one.
//
// This is necessary to properly handle the special symbol "*", which
// represents the maximum sequence number or UID in the mailbox.
//
// This function also handles the special SEARCHRES marker "$".
func (mbox *MailboxView) staticNumSet(numSet imap.NumSet) imap.NumSet {
	if imap.IsSearchRes(numSet) {
		return mbox.searchRes
	}

	switch set := numSet.(type) {
	case imap.SeqSet:
		if !set.Dynamic() {
			return set
		}
		// Pending appends are not addressable yet, and pending expunges
		// still are. Use the largest number the client can name.
		last := mbox.tracker.EncodeNumMessages()
		if last == 0 {
			return imap.SeqSet(nil)
		}
		resolved := make(imap.SeqSet, 0, len(set))
		for _, r := range set {
			resolved.AddRange(resolveStar(r.Start, last), resolveStar(r.Stop, last))
		}
		return resolved
	case imap.UIDSet:
		return mbox.staticUIDSet(set)
	}
	return numSet
}

// staticUIDSet resolves * once under the mailbox lock. The last assigned
// UID may have been expunged. UIDNEXT itself applies only in an empty
// mailbox (RFC 9051 §9).
func (mbox *Mailbox) staticUIDSet(set imap.UIDSet) imap.UIDSet {
	if !set.Dynamic() {
		return set
	}
	last := mbox.uidNext
	if n := len(mbox.l); n != 0 {
		last = mbox.l[n-1].uid
	}
	// Resolving * can reverse a range or put it before earlier entries
	// (e.g. 1,99,* with last UID 2). Keep the set sorted for Contains.
	resolved := make(imap.UIDSet, 0, len(set))
	for _, r := range set {
		resolved.AddRange(resolveStar(r.Start, last), resolveStar(r.Stop, last))
	}
	return resolved
}

func resolveStar[T ~uint32](n, last T) T {
	if n == 0 {
		return last
	}
	return n
}
