package imapserver

import (
	"context"
	"fmt"

	"github.com/emersion/go-sasl"
	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/internal/imapwire"
)

var errAuthFailed = &imap.Error{
	Type: imap.StatusResponseTypeNo,
	Code: imap.ResponseCodeAuthenticationFailed,
	Text: "Authentication failed",
}

// ErrAuthFailed is returned by Session.Login on authentication failure.
var ErrAuthFailed = errAuthFailed

// GreetingData is the data associated with an IMAP greeting.
type GreetingData struct {
	PreAuth bool
}

// NumKind describes how a number should be interpreted: either as a sequence
// number, either as a UID.
type NumKind int

const (
	NumKindSeq = NumKind(imapwire.NumKindSeq)
	NumKindUID = NumKind(imapwire.NumKindUID)
)

// String implements fmt.Stringer.
func (kind NumKind) String() string {
	switch kind {
	case NumKindSeq:
		return "seq"
	case NumKindUID:
		return "uid"
	default:
		panic(fmt.Errorf("imapserver: unknown NumKind %d", kind))
	}
}

func (kind NumKind) wire() imapwire.NumKind {
	return imapwire.NumKind(kind)
}

// Session is an IMAP session.
//
// The context passed to blocking methods is cancelled when the connection is
// torn down (client disconnect or server shutdown). Backends should propagate
// it into blocking work (database queries, object-storage reads, …) so that
// in-flight operations are abandoned when the client goes away. It is the same
// context returned by Conn.Context.
type Session interface {
	Close() error

	// Not authenticated state
	Login(ctx context.Context, username, password string) error

	// Authenticated state
	Select(ctx context.Context, mailbox string, options *imap.SelectOptions) (*imap.SelectData, error)
	Create(ctx context.Context, mailbox string, options *imap.CreateOptions) error
	Delete(ctx context.Context, mailbox string) error
	Rename(ctx context.Context, w *RenameWriter, mailbox, newName string, options *imap.RenameOptions) error
	Subscribe(ctx context.Context, mailbox string) error
	Unsubscribe(ctx context.Context, mailbox string) error
	List(ctx context.Context, w *ListWriter, ref string, patterns []string, options *imap.ListOptions) error
	Status(ctx context.Context, mailbox string, options *imap.StatusOptions) (*imap.StatusData, error)

	// Append must consume all r.Size() bytes and check read errors before
	// committing the message. A read error, including invalid command framing,
	// must leave the mailbox unchanged.
	Append(ctx context.Context, mailbox string, r imap.LiteralReader, options *imap.AppendOptions) (*imap.AppendData, error)

	// Poll delivers pending updates for the selected mailbox at a command sync
	// point. Pending updates must stay queued when they cannot be delivered, so
	// that the client's sequence-number view stays consistent.
	//
	// Poll is also called before UID FETCH, to announce new messages. FETCH
	// responses must not be written then: see UpdateWriter.FetchAllowed.
	//
	// With the NOTIFY extension (RFC 5465) in use, the library does not call
	// Poll when the client's watch disables message events for the selected
	// mailbox (a watch without a SELECTED specifier, or NOTIFY NONE), except
	// for the commands named below; see SessionNotify for the events the
	// backend itself must filter, and SessionNotify.NotifyPoll for how the
	// backend keeps the queue that builds up behind such a watch bounded.
	//
	// EXPUNGE and UID EXPUNGE call Poll under any watch: each message they
	// removed has to be reported before their tagged OK (RFC 9051 section
	// 6.4.3, RFC 4315 section 2.1). Updates are delivered in order, so whatever
	// else is pending is reported along with them, apart from the flag changes
	// which the watch leaves out (w.FlagChangeAllowed).
	//
	// Every NOTIFY command whose SetNotify call returned nil calls Poll as
	// well, for the changes accumulated so far, whatever the new watch asks for
	// (RFC 5465 section 3.1: NOTIFY SET implies an implicit NOOP). That call
	// allows expunges, and its w.FlagChangeAllowed reports true, so everything
	// pending is to be written. It runs once SetNotify has installed the watch,
	// and before NotifyPoll is started for it. Its result decides whether the
	// command succeeds: an error is answered with a tagged NO, or with what an
	// *imap.Error asks for. The watch which SetNotify accepted stays installed
	// all the same: the library applies its filter to the commands which
	// follow, and starts NotifyPoll for it.
	//
	// Poll can be called twice at the sync point of one command. If a
	// notification overflow is declared once the sync point has started, and
	// its response gets ahead of the tagged OK, the sync point runs once more:
	// the updates which the overflow releases have to precede the tagged OK
	// (see UpdateWriter.WriteNotificationOverflow). The second call is not
	// subject to the watch, which the overflow has ended, and allowExpunge is
	// what it was for the first. Both are in addition to the call which
	// precedes UID FETCH, so one UID FETCH can call Poll three times.
	Poll(ctx context.Context, w *UpdateWriter, allowExpunge bool) error

	// Idle continuously delivers updates until stop is closed.
	//
	// A backend implementing SessionNotify must honor the installed watch here
	// as well: RFC 5465 section 4 requires IDLE to deliver exactly the events
	// the client requested with NOTIFY. The usual implementation lets the
	// NotifyPoll pump be the only source of updates while a watch is installed,
	// and simply waits for stop.
	Idle(ctx context.Context, w *UpdateWriter, stop <-chan struct{}) error

	// Selected state
	Unselect(ctx context.Context) error
	Expunge(ctx context.Context, w *ExpungeWriter, uids *imap.UIDSet) error
	Search(ctx context.Context, kind NumKind, criteria *imap.SearchCriteria, options *imap.SearchOptions) (*imap.SearchData, error)
	Sort(ctx context.Context, kind NumKind, sortCriteria []imap.SortCriterion, charset string, searchCriteria *imap.SearchCriteria, options *imap.SortOptions) (*imap.SortData, error)
	// Fetch writes the requested data items of each message.
	//
	// A BODY or BINARY section without Peek implicitly sets \Seen. The library
	// sets Peek on every section after EXAMINE, and after a READ-ONLY SELECT
	// without PermanentFlags. After a READ-ONLY SELECT with any PermanentFlags it
	// does not, so the backend must decide whether \Seen in particular may be
	// set, as in Store. When it sets \Seen, it should include the new FLAGS and
	// MODSEQ in the FETCH response itself: an update queued on a SessionTracker
	// is a notification, which NOTIFY (RFC 5465) can filter out.
	Fetch(ctx context.Context, w *FetchWriter, numSet imap.NumSet, options *imap.FetchOptions) error
	// Store alters message flags. The backend must enforce per-flag rights for
	// every operation, including removals implied by FLAGS replacement. STORE
	// can reach this method after a READ-ONLY SELECT advertising nonempty
	// PermanentFlags (for example, private Seen); this is not permission to
	// change shared flags. EXAMINE still blocks all STORE calls.
	//
	// A conditional store (options.Conditional)
	// that leaves messages untouched because they failed the UNCHANGEDSINCE
	// precondition reports them by returning an *imap.Error whose Type is
	// StatusResponseTypeOK (or StatusResponseTypeNo for expunged messages) and
	// whose Code carries the failed set — see imap.ModifiedResponseCode. Such
	// an error is a successful completion, not a failure: wrappers must
	// forward it unmodified (or wrap with %w), or the tagged OK [MODIFIED]
	// line becomes an internal server error.
	Store(ctx context.Context, w *FetchWriter, numSet imap.NumSet, flags *imap.StoreFlags, options *imap.StoreOptions) error
	Copy(ctx context.Context, numSet imap.NumSet, dest string) (*imap.CopyData, error)
}

// SessionNamespace is an IMAP session which supports NAMESPACE.
type SessionNamespace interface {
	Session

	// Authenticated state
	Namespace(ctx context.Context) (*imap.NamespaceData, error)
}

// SessionMove is an IMAP session which supports MOVE.
type SessionMove interface {
	Session

	// Selected state
	Move(ctx context.Context, w *MoveWriter, numSet imap.NumSet, dest string) error
}

// SessionIMAP4rev2 is an IMAP session which supports IMAP4rev2.
type SessionIMAP4rev2 interface {
	Session
	SessionNamespace
	SessionMove
}

// SessionSASL is an IMAP session which supports its own set of SASL
// authentication mechanisms.
type SessionSASL interface {
	Session
	AuthenticateMechanisms() []string
	Authenticate(mech string) (sasl.Server, error)
}

// SessionUnauthenticate is an IMAP session which supports UNAUTHENTICATE.
type SessionUnauthenticate interface {
	Session

	// Authenticated state
	Unauthenticate(ctx context.Context) error
}

// SessionAppendLimit is an IMAP session which has the same APPEND limit for
// all mailboxes.
type SessionAppendLimit interface {
	Session

	// AppendLimit returns the maximum size in bytes that can be uploaded to
	// this server in an APPEND command.
	AppendLimit() uint32
}

// SessionSearchRes is an IMAP session which keeps the SEARCHRES "$" variable
// (RFC 5182), which Search and MultiSearch set for the SAVE result option.
type SessionSearchRes interface {
	Session

	// Selected state

	// ResetSearchRes empties "$". The server calls it when it fails a SEARCH
	// or ESEARCH with the SAVE result option with NO itself, without calling
	// Search or MultiSearch: RFC 5182 §2.1 has such a command set "$" to the
	// empty sequence. This includes unsupported CHARSET and literal-size
	// refusals while parsing. Once Search or MultiSearch is called, the
	// backend is responsible for handling its own SAVE failures.
	ResetSearchRes()
}

// SessionHighestModSeq is an IMAP session which can report the HIGHESTMODSEQ
// of the selected mailbox after SELECT/EXAMINE.
//
// RFC 7162 §3.1: "A first CONDSTORE enabling command executed in the session
// with a mailbox selected MUST cause the server to return HIGHESTMODSEQ ...
// for the mailbox (if any is selected), unless the server has sent a NOMODSEQ
// ... response code when the currently selected mailbox was selected." The
// server only knows the value SELECT returned, so for that response it asks
// the session.
//
// It also asks after a command that wrote a MODSEQ FETCH data item, and
// writes the value if that item is above it. RFC 7162 §3.2: "if the server
// sends MODSEQ FETCH data items while EXPUNGE (or VANISHED) replies with
// lower mod-sequences being delayed, the server MUST send the HIGHESTMODSEQ
// response code with a lower value than the EXPUNGE's mod-sequence."
//
// Without this interface neither response is sent.
type SessionHighestModSeq interface {
	Session

	// Selected state

	// HighestModSeq returns the mod-sequence of the selected mailbox up to
	// which every change has been reported to the client. The client adopts
	// it "even if it has seen higher mod-sequences" (RFC 7162 §6), so it must
	// not cover a change that is still queued, such as an EXPUNGE held back
	// by a FETCH, STORE or SEARCH. At command completion it is called after
	// the command's responses and post-command Poll, so a change those delivered
	// may be covered. It is also called before closing the selected mailbox,
	// after stopping its NOTIFY pump. 0 sends nothing. The response encoder is held
	// while this is queried. It must return promptly without writing protocol
	// responses or waiting for response writers (including NotifyPoll), or for
	// locks those writers hold. A cached or atomic snapshot avoids this lock
	// inversion.
	HighestModSeq() uint64
}

// SessionCapabilities is an IMAP session which can provide its current
// capabilities for capability filtering.
type SessionCapabilities interface {
	Session

	// GetCapabilities returns the session-specific capabilities.
	// This allows sessions to filter capabilities based on client behavior
	// or other session-specific factors.
	GetCapabilities() imap.CapSet
}

// SessionAdditionalCaps is an IMAP session which advertises extra, non-standard
// capability tokens verbatim, in addition to the capabilities the server derives
// from the session's feature set.
//
// Unlike GetCapabilities (which is filtered through the server's known-capability
// allowlist in availableCaps), the tokens returned here are emitted as-is and in
// every connection state — including the unauthenticated greeting. This is the
// mechanism for advertising vendor/experimental tokens that the library does not
// otherwise recognize (e.g. a server-type fingerprint a client keys behavior on).
type SessionAdditionalCaps interface {
	Session

	// AdditionalCapabilities returns extra capability tokens to advertise
	// verbatim. They are appended (de-duplicated) to the standard set.
	AdditionalCapabilities() []imap.Cap
}

// SessionNotify is an IMAP session which supports the NOTIFY extension
// (RFC 5465).
//
// The connection advertises the NOTIFY capability only when the session
// implements this interface (and the server is configured with
// imap.CapNotify).
type SessionNotify interface {
	Session

	// SetNotify installs, replaces or clears the connection's notification
	// watch. It is invoked synchronously on the connection's command
	// goroutine while no NotifyPoll call is running.
	//
	// options is nil for NOTIFY NONE, otherwise it describes the requested
	// watch. The options have already been checked against the structural
	// rules of RFC 5465 (event pairing, single SELECTED group, fetch-atts
	// placement); the backend is responsible for rejecting events it does
	// not support by returning *UnsupportedNotifyEventError, which the
	// server translates into a tagged NO with the BADEVENT response code.
	//
	// The per-mailbox access checks of RFC 5465 section 3.1 are also the
	// backend's: a named mailbox that does not exist, or that the user cannot
	// LIST, must be ignored silently, and one the user can LIST but lacks the
	// rights to monitor must be reported with an untagged LIST carrying
	// imap.MailboxAttrNoAccess (written with UpdateWriter.WriteList). Section
	// 5.9 extends this to later changes: monitoring stops when access is lost
	// and resumes when it is granted again.
	//
	// If options.Status is set, the implementation must write the initial
	// STATUS responses for matching non-selected mailboxes to w before
	// returning, so that they precede NOTIFY's tagged OK (RFC 5465
	// section 3.1).
	//
	// On error, the previously installed watch (if any) must be left in
	// effect.
	SetNotify(ctx context.Context, options *imap.NotifyOptions, w *UpdateWriter) error

	// NotifyPoll delivers notifications for the watch installed by
	// SetNotify, writing to w until stop is closed or ctx is cancelled. It
	// runs on a dedicated goroutine, concurrently with command processing on
	// the connection; individual responses are serialized with command
	// output by the library.
	//
	// Only the message events requested with the SELECTED/SELECTED-DELAYED
	// specifier may be reported for the selected mailbox; omitting that
	// specifier "is the same as specifying SELECTED NONE" (RFC 5465 section
	// 3.1). The library enforces this for the per-command sync points (it
	// skips Session.Poll, with the exceptions listed there, and drops
	// unrequested flag updates), but the backend must not push such updates
	// from NotifyPoll or Idle either.
	//
	// EXPUNGE/VANISHED updates for the selected mailbox must only be
	// delivered while w.ExpungeAllowed() reports true (and, with
	// SELECTED-DELAYED, only at the sync points of RFC 5465 section 6.1.2 —
	// most backends simply leave delayed expunges queued for the regular
	// per-command Poll).
	//
	// The library calls NotifyPoll once the tagged OK of the NOTIFY command has
	// been written, so that a notification overflow declared for the new watch
	// follows the response which installs it. Events raised after SetNotify
	// returned belong to the watch: the backend must keep them until NotifyPoll
	// runs, as it must while the pump is stopped around a change of the
	// selected mailbox.
	//
	// NotifyPoll is started for every NOTIFY command whose SetNotify call
	// returned nil, NOTIFY NONE included. That is every successful NOTIFY
	// command, and also one which fails after SetNotify, at its Poll call (see
	// Session.Poll): the backend has the watch all the same. NotifyPoll is then
	// started without waiting for the tagged response of the command.
	//
	// While message events for the selected mailbox are suppressed, by NOTIFY
	// NONE or by a watch without a SELECTED specifier, its updates cannot be
	// delivered and stay queued (SessionTracker.QueuedUpdates for a
	// tracker-based backend). The Poll call of the NOTIFY command which
	// installed the watch has emptied that queue. Of the commands that follow,
	// only EXPUNGE, UID EXPUNGE and another NOTIFY call Poll (see Session.Poll),
	// and the client need not send any of them, so NotifyPoll is where a
	// backend bounds the queue. Once it grows past a limit of its choosing, the
	// backend drops its watch, declares a notification overflow with
	// w.WriteNotificationOverflow, in that order (see there), and returns nil.
	// A backend with nothing left to do, for example after that overflow, may
	// return nil promptly: the connection stays up. The library may still
	// invoke NotifyPoll again (it restarts the pump around every change of the
	// selected mailbox), so the backend must keep returning promptly until a
	// new watch is installed with SetNotify.
	//
	// The flag updates queued under a watch which reports message events for
	// the selected mailbox but not FlagChange have nothing written for them
	// when they are delivered under that watch, and should not count towards
	// that limit: a tracker-based backend removes them from NotifyPoll with
	// SessionTracker.DiscardMessageFlags (see there, also for the two cases in
	// which they would still have been written).
	NotifyPoll(ctx context.Context, w *UpdateWriter, stop <-chan struct{}) error
}

// SessionMetadata is an IMAP session which supports the METADATA extension (RFC 5464).
type SessionMetadata interface {
	Session

	// GetMetadata retrieves server or mailbox annotations.
	// If mailbox is empty string "", retrieve server annotations.
	// entries contains the list of entry names to retrieve.
	GetMetadata(ctx context.Context, mailbox string, entries []string, options *imap.GetMetadataOptions) (*imap.GetMetadataData, error)

	// SetMetadata sets or removes server or mailbox annotations.
	// If mailbox is empty string "", set server annotations.
	// To remove an entry, set its value to nil.
	SetMetadata(ctx context.Context, mailbox string, entries map[string]*[]byte) error
}

// SessionMetadataMaxSize is an IMAP session which accepts SETMETADATA values
// up to a given size.
//
// A value sent as a literal larger than the limit is refused before it is
// read, with a tagged NO and the "[METADATA MAXSIZE NNN]" response code of
// RFC 5464 §4.3. Without this interface the limit is 4096 octets, the bound of
// other buffered literals. A value sent as a quoted string is not checked: it
// is bounded by the command size, and the session checks it as it sees fit.
//
// The literal values of one command together are limited to 4 MiB, or to one
// value at this limit if that is more; a literal past that is refused with
// NO [LIMIT].
type SessionMetadataMaxSize interface {
	SessionMetadata

	// MetadataMaxSize returns the largest value, in octets, that SETMETADATA
	// accepts. 0 keeps the default limit.
	MetadataMaxSize() uint32
}
