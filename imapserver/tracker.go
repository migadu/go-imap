package imapserver

import (
	"fmt"
	"slices"
	"sync"

	"github.com/migadu/go-imap"
)

// MailboxTracker tracks the state of a mailbox.
//
// A mailbox can have multiple sessions listening for updates. Each session has
// its own view of the mailbox, because IMAP clients asynchronously receive
// mailbox updates.
type MailboxTracker struct {
	mutex sync.Mutex
	// numMessages is the server's count. It is read and written ONLY under
	// `mutex`: queueUpdate needs the whole read-check-write to be one step, or
	// two concurrent expunges can each pass the range check and then decrement
	// past zero.
	//
	// No SessionTracker reads it. Each session carries its own copy
	// (SessionTracker.numMessages), written in the same critical section as the
	// update that moved it is appended to that session's queue, so a session's
	// readers see a count and a queue that agree with each other while holding
	// only the session's mutex. They could not take this one — queueUpdate holds
	// it and then takes each session's mutex to enqueue, so the reverse order
	// deadlocks — and reading it outside any lock (or through an atomic) was
	// wrong in a subtler way: the store landed AFTER the fan-out, so a reader
	// could find an expunge already in its queue and a count that had not yet
	// absorbed it, and EncodeNumMessages then undid an expunge the count never
	// applied, answering one more than the client could name.
	numMessages uint32
	sessions    map[*SessionTracker]struct{}
}

// NewMailboxTracker creates a new mailbox tracker.
func NewMailboxTracker(numMessages uint32) *MailboxTracker {
	return &MailboxTracker{
		numMessages: numMessages,
		sessions:    make(map[*SessionTracker]struct{}),
	}
}

// NewSession creates a new session tracker for the mailbox.
//
// The caller must call SessionTracker.Close once they are done with the
// session.
func (t *MailboxTracker) NewSession() *SessionTracker {
	t.mutex.Lock()
	// Seed the session's count under the mailbox mutex, in the same critical
	// section as its registration: no update can land between the two, so the
	// session starts with an empty queue and a count that agrees with it.
	st := &SessionTracker{mailbox: t, numMessages: t.numMessages}
	t.sessions[st] = struct{}{}
	t.mutex.Unlock()
	return st
}

func (t *MailboxTracker) queueUpdate(update *trackerUpdate, source *SessionTracker) error {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	// These are backend invariant violations. Return an error instead of
	// panicking: MailboxTracker is a shared entry point that backends call from
	// arbitrary goroutines (not just IDLE, which recovers), so a panic here would
	// crash whatever goroutine reported the inconsistency — often the whole
	// process.
	if update.expunge != 0 && update.expunge > t.numMessages {
		return fmt.Errorf("imapserver: expunge sequence number (%v) out of range (%v messages in mailbox)", update.expunge, t.numMessages)
	}
	if update.numMessages != 0 && update.numMessages < t.numMessages {
		return fmt.Errorf("imapserver: cannot decrease mailbox number of messages from %v to %v", t.numMessages, update.numMessages)
	}

	// Capture the current count before applying the update so that
	// EncodeSeqNum can determine which seqNums are new (not yet seen
	// by the client).
	if update.numMessages != 0 {
		update.prevNumMessages = t.numMessages
	}

	switch {
	case update.expunge != 0:
		t.numMessages--
	case update.numMessages != 0:
		t.numMessages = update.numMessages
	}

	// Hand every session the post-update count together with the update, so
	// each writes both under its own mutex in one step. The source session is
	// spared the update but not the count: today only flag updates carry a
	// source and they never move the count, but the count must stay right by
	// construction rather than by that coincidence.
	for st := range t.sessions {
		st.queueUpdate(update, t.numMessages, source != nil && st == source)
	}
	return nil
}

// QueueExpunge queues a new EXPUNGE update.
//
// uid is the UID of the expunged message. It is used to emit a VANISHED response
// (RFC 7162 §3.2.10) instead of EXPUNGE for QRESYNC-enabled sessions.
//
// Passing a non-zero uid is part of the contract for QRESYNC support: a zero uid
// silently degrades the update to a classic EXPUNGE for every session, including
// QRESYNC-enabled ones (see Poll). Nothing reports that downgrade — the command
// still succeeds — so a backend that has the UID at hand and passes 0 anyway
// leaves QRESYNC clients resynchronizing off sequence numbers. Pass 0 only when
// no UID is genuinely available.
//
// It returns an error (rather than panicking) if seqNum is 0 or out of range, so
// a backend bug cannot crash the calling goroutine.
func (t *MailboxTracker) QueueExpunge(seqNum uint32, uid imap.UID) error {
	if seqNum == 0 {
		return fmt.Errorf("imapserver: invalid expunge message sequence number")
	}
	return t.queueUpdate(&trackerUpdate{expunge: seqNum, expungeUID: uid}, nil)
}

// QueueNumMessages queues a new EXISTS update. It returns an error if n would
// decrease the tracked message count.
//
// Zero is never queued: trackerUpdate uses it to mean "not an EXISTS", so a
// queued EXISTS 0 reached Poll as an update of no known kind and panicked the
// session. It is a decrease (an error) unless the mailbox is already empty, in
// which case it changes nothing and is dropped.
func (t *MailboxTracker) QueueNumMessages(n uint32) error {
	if n == 0 {
		t.mutex.Lock()
		defer t.mutex.Unlock()
		if t.numMessages != 0 {
			return fmt.Errorf("imapserver: cannot decrease mailbox number of messages from %v to 0", t.numMessages)
		}
		return nil
	}
	// TODO: merge consecutive NumMessages updates
	return t.queueUpdate(&trackerUpdate{numMessages: n}, nil)
}

// QueueMailboxFlags queues a new FLAGS update.
func (t *MailboxTracker) QueueMailboxFlags(flags []imap.Flag) error {
	if flags == nil {
		flags = []imap.Flag{}
	}
	return t.queueUpdate(&trackerUpdate{mailboxFlags: flags}, nil)
}

// QueueMessageFlags queues a new FETCH FLAGS update.
//
// modSeq is the modification sequence (RFC 7162) of the flag change. When non-zero
// and the receiving session is CONDSTORE-aware, it is emitted as a MODSEQ data item
// in the unsolicited FETCH response so the client can advance its per-message modseq
// instead of falling back to a full re-sync. Pass 0 when no modseq is available.
//
// If source is not nil, the update won't be dispatched to it.
func (t *MailboxTracker) QueueMessageFlags(seqNum uint32, uid imap.UID, flags []imap.Flag, modSeq uint64, source *SessionTracker) error {
	return t.queueUpdate(&trackerUpdate{fetch: &trackerUpdateFetch{
		seqNum: seqNum,
		uid:    uid,
		flags:  flags,
		modSeq: modSeq,
	}}, source)
}

type trackerUpdate struct {
	expunge         uint32
	expungeUID      imap.UID // UID of the expunged message; enables VANISHED (RFC 7162) for QRESYNC sessions
	numMessages     uint32
	prevNumMessages uint32 // numMessages before this update; used by EncodeSeqNum
	mailboxFlags    []imap.Flag
	fetch           *trackerUpdateFetch
}

type trackerUpdateFetch struct {
	seqNum uint32
	uid    imap.UID
	flags  []imap.Flag
	modSeq uint64
}

// SessionTracker tracks the state of a mailbox for an IMAP client.
type SessionTracker struct {
	mailbox *MailboxTracker

	// deliverMutex serializes Poll calls end-to-end (dequeue + network
	// write), so a batch dequeued by one goroutine is fully written before
	// another goroutine dequeues and writes the next. Without it, two
	// concurrent flushers — e.g. the command loop and a NOTIFY pump — can
	// dequeue batches under `mutex`, release it, and then interleave their
	// writes, delivering EXPUNGE/EXISTS out of order and corrupting the
	// client's sequence-number view. It is a separate lock from `mutex`
	// (which only guards `queue`/`updates`) so queueUpdate never blocks on a
	// slow network write.
	deliverMutex sync.Mutex

	mutex sync.Mutex
	// numMessages is the server's count as of the last update appended to
	// `queue` — never behind the queue, never ahead of it — because the two are
	// written in one critical section (see queueUpdate). It is what the three
	// readers below reconcile the queue against; see MailboxTracker.numMessages
	// for why they must not read the mailbox's copy.
	numMessages uint32
	queue       []trackerUpdate
	updates     chan<- struct{}
}

// Close unregisters the session.
//
// After Close, DecodeSeqNum, EncodeSeqNum and EncodeNumMessages return 0
// rather than reporting a view of a mailbox the session has left: a NOTIFY
// pump goroutine may still hold a reference to this tracker and call them after
// a concurrent UNSELECT/SELECT closed it. The t.mailbox field is cleared under
// t.mutex so those readers observe the change race-free.
func (t *SessionTracker) Close() {
	t.mutex.Lock()
	mailbox := t.mailbox
	t.mailbox = nil
	t.mutex.Unlock()

	if mailbox != nil {
		mailbox.mutex.Lock()
		delete(mailbox.sessions, t)
		mailbox.mutex.Unlock()
	}
}

// queueUpdate appends update and records numMessages, the server's count once
// the update is applied, in one critical section. skip spares the queue append
// (the update's source session already knows about it) but never the count.
func (t *SessionTracker) queueUpdate(update *trackerUpdate, numMessages uint32, skip bool) {
	t.mutex.Lock()
	t.numMessages = numMessages
	if skip {
		t.mutex.Unlock()
		return
	}
	t.queue = append(t.queue, *update)
	updates := t.updates
	t.mutex.Unlock()

	if updates != nil {
		select {
		case updates <- struct{}{}:
			// we notified SessionTracker.Idle about the update
		default:
			// skip the update
		}
	}
}

// Poll dequeues pending mailbox updates for this session.
//
// Poll is safe to call from multiple goroutines: calls are serialized so each
// dequeued batch is written to the client atomically, preserving update
// ordering (a NOTIFY pump and the command loop may both flush this tracker).
func (t *SessionTracker) Poll(w *UpdateWriter, allowExpunge bool) error {
	return t.PollWith(w, allowExpunge, nil)
}

// PollWith is Poll with a follow-up write that must not be interleaved with
// another flush.
//
// after runs once the pending updates have been written, while the delivery
// lock is still held. A NOTIFY backend uses it for the FETCH responses of the
// MessageNew fetch-atts (RFC 5465 §5.2): their sequence numbers are computed
// from the state Poll just delivered, so another goroutine flushing an EXPUNGE
// in between would renumber the client's view and make those responses point
// at the wrong messages. Encode the sequence numbers inside after, not before
// the call.
func (t *SessionTracker) PollWith(w *UpdateWriter, allowExpunge bool, after func() error) error {
	t.deliverMutex.Lock()
	defer t.deliverMutex.Unlock()

	if err := t.poll(w, allowExpunge); err != nil {
		return err
	}
	if after != nil {
		return after()
	}
	return nil
}

// poll delivers pending updates. The delivery lock must be held.
func (t *SessionTracker) poll(w *UpdateWriter, allowExpunge bool) error {
	var updates []trackerUpdate
	t.mutex.Lock()
	if allowExpunge {
		updates = t.queue
		t.queue = nil
	} else {
		stopIndex := -1
		for i, update := range t.queue {
			if update.expunge != 0 {
				stopIndex = i
				break
			}
			updates = append(updates, update)
		}
		if stopIndex >= 0 {
			t.queue = t.queue[stopIndex:]
		} else {
			t.queue = nil
		}
	}
	if !w.FetchAllowed() {
		var kept []trackerUpdate
		updates, kept = splitNewMessages(updates)
		t.queue = append(kept, t.queue...)
	}
	t.mutex.Unlock()

	// RFC 7162 §3.2.10: once QRESYNC is enabled, expunges are reported as
	// VANISHED (by UID) rather than EXPUNGE (by sequence number). Coalesce
	// consecutive expunges into a single VANISHED set, flushing it before any
	// other kind of update so response ordering is preserved.
	qresync := w.conn != nil && w.conn.enabledHas(imap.CapQResync)
	var vanished imap.UIDSet
	flushVanished := func() error {
		if len(vanished) == 0 {
			return nil
		}
		uids := vanished
		vanished = nil
		return w.WriteVanished(uids)
	}

	for _, update := range updates {
		var err error
		switch {
		case update.expunge != 0:
			// A QRESYNC session with a known UID gets VANISHED; otherwise fall
			// back to the classic EXPUNGE (by sequence number).
			if qresync && update.expungeUID != 0 {
				vanished.AddNum(update.expungeUID)
				continue
			}
			if err = flushVanished(); err != nil {
				return err
			}
			err = w.WriteExpunge(update.expunge)
		case update.numMessages != 0:
			if err = flushVanished(); err != nil {
				return err
			}
			err = w.WriteNumMessages(update.numMessages)
		case update.mailboxFlags != nil:
			if err = flushVanished(); err != nil {
				return err
			}
			err = w.WriteMailboxFlags(update.mailboxFlags)
		case update.fetch != nil:
			if err = flushVanished(); err != nil {
				return err
			}
			err = w.WriteMessageFlags(update.fetch.seqNum, update.fetch.uid, update.fetch.flags, update.fetch.modSeq)
		default:
			panic(fmt.Errorf("imapserver: unknown tracker update %#v", update))
		}
		if err != nil {
			return err
		}
	}
	return flushVanished()
}

// splitNewMessages splits updates into the ones to deliver for the client to
// know about all new messages, and the ones to keep for later. The first never
// include FETCH responses.
func splitNewMessages(updates []trackerUpdate) (deliver, keep []trackerUpdate) {
	end := 0 // of the updates up to the last EXISTS
	for i, update := range updates {
		if update.numMessages != 0 {
			end = i + 1
		}
	}

	for _, update := range updates[:end] {
		if update.fetch != nil {
			// Other sessions share the original.
			fetch := *update.fetch
			keep = append(keep, trackerUpdate{fetch: &fetch})
			continue
		}
		deliver = append(deliver, update)
		if update.expunge == 0 {
			continue
		}
		// This EXPUNGE overtakes the FETCH responses kept so far.
		keep = slices.DeleteFunc(keep, func(kept trackerUpdate) bool {
			return kept.fetch.seqNum == update.expunge
		})
		for _, kept := range keep {
			if kept.fetch.seqNum > update.expunge {
				kept.fetch.seqNum--
			}
		}
	}
	return deliver, append(keep, updates[end:]...)
}

// QueuedUpdates returns the number of updates waiting to be delivered to this
// session.
//
// It grows without bound while the client's NOTIFY watch disables message
// events for the selected mailbox (RFC 5465 section 3.1: NOTIFY NONE, or a
// watch without a SELECTED specifier): the updates cannot be delivered, and
// dropping them would desynchronise the client's sequence numbers. A backend
// should therefore check it from SessionNotify.NotifyPoll. Session.Poll is not
// enough: of the commands sent while the suppression is in effect, only
// EXPUNGE, UID EXPUNGE and NOTIFY call it, and the client need not send any of
// them. Past a limit of its choosing, the backend declares a notification
// overflow with UpdateWriter.WriteNotificationOverflow, which tells the client
// its notifications are off (RFC 5465 section 5.8) and lets the server resume
// ordinary delivery, draining the queue.
//
// A watch that reports message events for the selected mailbox but not
// FlagChange is a different case. The flag updates queued under it are
// delivered with the others, and UpdateWriter.WriteMessageFlags writes nothing
// for them, so they are not a backlog and should not be counted.
// DiscardMessageFlags removes them and returns the number of updates left. See
// there for the two cases in which they would have been written after all.
func (t *SessionTracker) QueuedUpdates() int {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	return len(t.queue)
}

// DiscardMessageFlags removes the flag updates from this session's queue: the
// ones queued with MailboxTracker.QueueMessageFlags, including those a Poll
// kept back for later because FETCH responses were not allowed. It returns the
// number of updates left, which is what QueuedUpdates would return afterwards.
// Removing and counting are one step, so a flag update queued meanwhile is
// never counted.
//
// A backend may call it only while the client's NOTIFY watch reports message
// events for the selected mailbox but not FlagChange (RFC 5465 section 3.1).
// Under such a watch UpdateWriter.WriteMessageFlags writes nothing for these
// updates when they are delivered, be it from Session.Poll, Session.Idle or
// SessionNotify.NotifyPoll, so they are not a backlog. They should not count
// towards a limit on QueuedUpdates, and they should not stay in memory until
// the client sends a command, which is what it takes when they are queued
// behind an expunge that is being held back.
//
// They are written in two cases only, and a backend which has discarded them
// withholds them there as well. The Session.Poll call of a NOTIFY command is
// exempt from the watch: it returns the changes accumulated so far, whatever
// the new watch asks for (see Session.Poll), and with them the flag updates
// which are still queued. And a notification overflow ends the watch, after
// which the updates still queued are reported as before NOTIFY was used,
// normally by the client's next command.
//
// The place to call it is SessionNotify.NotifyPoll, which does not run while a
// NOTIFY command is in progress. It must not be called from SetNotify, which
// runs before the Session.Poll call of the same command: the flag updates
// queued at that point may have been held back for the client under the
// previous watch, and that call is there to return them. Under any other
// watch, after NOTIFY NONE and without NOTIFY, the client is still owed the
// flag changes and they must stay queued.
//
// The updates left keep their order and their meaning. A flag update changes
// no message count and shifts no sequence number, so the updates behind it are
// delivered with the same numbers, and DecodeSeqNum, EncodeSeqNum and
// EncodeNumMessages answer as before. The responses can differ in one way:
// with QRESYNC enabled, expunges which a flag update kept apart in the queue
// are reported in one VANISHED response, for the same UIDs. A Poll in progress
// is not affected: the updates it is writing are no longer in the queue.
func (t *SessionTracker) DiscardMessageFlags() int {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	left := 0
	for i := range t.queue {
		if t.queue[i].fetch == nil {
			left++
		}
	}
	if left == len(t.queue) {
		return left
	}

	// Copy what is left, so that the memory of the removed updates is freed
	// even if the rest stays queued for a long time.
	var queue []trackerUpdate
	if left > 0 {
		queue = make([]trackerUpdate, 0, left)
		for _, update := range t.queue {
			if update.fetch == nil {
				queue = append(queue, update)
			}
		}
	}
	t.queue = queue
	return left
}

// Idle continuously writes mailbox updates.
//
// When the stop channel is closed, it returns.
//
// Idle cannot be invoked concurrently from two separate goroutines.
func (t *SessionTracker) Idle(w *UpdateWriter, stop <-chan struct{}) error {
	updates := make(chan struct{}, 64)
	t.mutex.Lock()
	ok := t.updates == nil
	if ok {
		t.updates = updates
	}
	t.mutex.Unlock()
	if !ok {
		return fmt.Errorf("imapserver: only a single SessionTracker.Idle call is allowed at a time")
	}

	defer func() {
		t.mutex.Lock()
		t.updates = nil
		t.mutex.Unlock()
	}()

	// Drain once now that the channel is registered. queueUpdate signals it
	// with a non-blocking send, so an update queued before registration left
	// no signal behind; without this poll it would wait for the next update to
	// wake the loop. It also delivers whatever accumulated before IDLE began.
	if err := t.Poll(w, true); err != nil {
		return err
	}

	for {
		select {
		case <-updates:
			if err := t.Poll(w, true); err != nil {
				return err
			}
		case <-stop:
			return nil
		}
	}
}

// DecodeSeqNum converts a message sequence number from the client view to the
// server view.
//
// Zero is returned if the message doesn't exist from the server point-of-view.
func (t *SessionTracker) DecodeSeqNum(seqNum uint32) uint32 {
	if seqNum == 0 {
		return 0
	}

	t.mutex.Lock()
	defer t.mutex.Unlock()

	if t.mailbox == nil {
		return 0 // tracker closed (see Close)
	}

	for _, update := range t.queue {
		if update.expunge == 0 {
			continue
		}
		if seqNum == update.expunge {
			return 0
		} else if seqNum > update.expunge {
			seqNum--
		}
	}

	if seqNum > t.numMessages {
		return 0
	}

	return seqNum
}

// EncodeSeqNum converts a message sequence number from the server view to the
// client view.
//
// Zero is returned if the message doesn't exist from the client point-of-view.
func (t *SessionTracker) EncodeSeqNum(seqNum uint32) uint32 {
	if seqNum == 0 {
		return 0
	}

	t.mutex.Lock()
	defer t.mutex.Unlock()

	if t.mailbox == nil {
		return 0 // tracker closed (see Close)
	}

	if seqNum > t.numMessages {
		return 0
	}

	for i := len(t.queue) - 1; i >= 0; i-- {
		update := t.queue[i]
		if update.numMessages != 0 {
			// Messages added by this update occupy positions
			//   (prevNumMessages+1) .. numMessages
			// from the server's perspective at the time of the append.
			// The client has not seen these messages yet, so they have no
			// client-side sequence number.
			if seqNum > update.prevNumMessages && seqNum <= update.numMessages {
				return 0
			}
			// seqNum <= prevNumMessages: the message existed before this
			// append, so no adjustment is needed for this update.
		}
		if update.expunge != 0 && seqNum >= update.expunge {
			seqNum++
		}
	}
	return seqNum
}

// EncodeNumMessages converts the number of messages in the mailbox from the
// server view to the client view.
//
// This is the value "*" refers to in a sequence set: the largest sequence
// number the client can currently name. It differs from the server's count in
// both directions -- a message that has been appended but not yet announced is
// not addressable, and a message whose expunge has not been dispatched yet
// still is.
func (t *SessionTracker) EncodeNumMessages() uint32 {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	if t.mailbox == nil {
		return 0 // tracker closed (see Close)
	}

	// Undo each pending update, newest first, to recover the count as of the
	// last one the client actually saw.
	n := t.numMessages
	for i := len(t.queue) - 1; i >= 0; i-- {
		update := &t.queue[i]
		if update.numMessages != 0 {
			// prevNumMessages is the count before this update, so an update
			// that announced more than one new message is undone correctly.
			n = update.prevNumMessages
		}
		if update.expunge != 0 {
			n++
		}
	}
	return n
}
