// Package imapclient implements an IMAP client.
//
// # Charset decoding
//
// By default, only basic charset decoding is performed. For non-UTF-8 decoding
// of message subjects and e-mail address names, users can set
// Options.WordDecoder. For instance, to use go-message's collection of
// charsets:
//
//	import (
//		"mime"
//
//		"github.com/emersion/go-message/charset"
//	)
//
//	options := &imapclient.Options{
//		WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader},
//	}
//	client, err := imapclient.DialTLS("imap.example.org:993", options)
package imapclient

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/internal/imapwire"
)

const (
	idleReadTimeout    = 30 * time.Minute // RFC 2177: re-IDLE every 29min
	respReadTimeout    = 30 * time.Second
	literalReadTimeout = 5 * time.Minute

	// maxResponseSize bounds the non-literal bytes of a single server response.
	// It defends against a hostile server that streams an unterminated
	// continuation or status-text line to exhaust client memory. Literals
	// (message bodies) are excluded from this budget and keep their own caps, so
	// this only limits response metadata (tags, ENVELOPE, BODYSTRUCTURE, SASL
	// challenges), which never legitimately approaches this size.
	maxResponseSize = 8 << 20 // 8 MiB

	cmdWriteTimeout     = 30 * time.Second
	literalWriteTimeout = 5 * time.Minute

	defaultDialTimeout = 30 * time.Second
)

// SelectedMailbox contains metadata for the currently selected mailbox.
type SelectedMailbox struct {
	Name           string
	NumMessages    uint32
	Flags          []imap.Flag
	PermanentFlags []imap.Flag
	// ReadOnly indicates that the mailbox is read-only.
	ReadOnly bool
}

func (mbox *SelectedMailbox) copy() *SelectedMailbox {
	copy := *mbox
	return &copy
}

// Options contains options for Client.
type Options struct {
	// TLS configuration for use by DialTLS and DialStartTLS. If nil, the
	// default configuration is used.
	TLSConfig *tls.Config
	// Raw ingress and egress data will be written to this writer, if any.
	// Note, this may include sensitive information such as credentials used
	// during authentication.
	DebugWriter io.Writer
	// Unilateral data handler.
	UnilateralDataHandler *UnilateralDataHandler
	// Decoder for RFC 2047 words.
	WordDecoder *mime.WordDecoder
	// Dialer to use when establishing connections with the Dial* functions.
	// If nil, a default dialer with a 30 second timeout is used.
	Dialer *net.Dialer
	// MaxLiteralSize caps the size of a single literal the client will
	// buffer in memory (e.g., for FetchMessageBuffer.Collect). Larger
	// literals must be consumed via the streaming API. Default 64 MiB.
	MaxLiteralSize int64
	// MaxFetchBufferSize caps the combined data buffered to route
	// FETCH responses: BODY, BINARY and metadata read before its UID, plus
	// metadata held until SELECT updates are complete. The cap covers every
	// message not yet consumed: a response that would go over it waits until
	// consumers free enough, as a streamed body waits for its reader. Zero
	// or negative values use the default of 64 MiB. At most 4096 items may be
	// buffered per response, including empty body sections.
	// A single response exceeding the limit fails the connection and its
	// pending commands. Responses with UID before their bodies keep streaming
	// without this cap. While re-selecting a mailbox, provisional responses
	// (including their syntax and storage overhead) share this budget until
	// CLOSED or tagged completion resolves their owner. They fail the
	// connection on exhaustion instead of waiting on their own journal.
	MaxFetchBufferSize int64
	// ResponseTimeout bounds how long to wait for a response while a command
	// is in flight, including the wait for its first byte. This is the window
	// in which an unresponsive server is detected. If zero, 30 seconds is used.
	//
	// It does not apply while IDLE is running, where silence is expected and
	// the much longer idle timeout governs instead.
	//
	// Lower it to notice a dead peer sooner; raise it for servers that are slow
	// to answer expensive commands. There is deliberately no value meaning "no
	// timeout": a client that never gives up is the bug this bounds.
	ResponseTimeout time.Duration
	// LiteralReadTimeout bounds how long to wait while reading a literal, i.e.
	// a message body or other large payload. If zero, 5 minutes is used.
	//
	// Raise it when fetching large messages over slow links. As with
	// ResponseTimeout, there is no value meaning "no timeout".
	LiteralReadTimeout time.Duration
	// AutoIdle makes the client run IDLE by itself while it has nothing else
	// to do. Once no command has been in flight for this long, and if the
	// server supports IDLE, the client starts IDLE; it ends it before the
	// next command is sent. Mailbox updates the server sends meanwhile reach
	// UnilateralDataHandler. If zero, the client never idles on its own.
	AutoIdle time.Duration
}

// responseTimeout returns ResponseTimeout, or the default if it is unset.
//
// Zero means "use the default" rather than "no timeout", so that an Options
// value written before these fields existed keeps its deadlines. setReadTimeout
// clears the deadline entirely for a non-positive duration, so passing the raw
// field through would silently leave such callers waiting forever.
func (options *Options) responseTimeout() time.Duration {
	if options.ResponseTimeout <= 0 {
		return respReadTimeout
	}
	return options.ResponseTimeout
}

// literalTimeout returns LiteralReadTimeout, or the default if it is unset.
// See responseTimeout for why zero means the default.
func (options *Options) literalTimeout() time.Duration {
	if options.LiteralReadTimeout <= 0 {
		return literalReadTimeout
	}
	return options.LiteralReadTimeout
}

func (options *Options) wrapReadWriter(rw io.ReadWriter) io.ReadWriter {
	if options.DebugWriter == nil {
		return rw
	}
	return struct {
		io.Reader
		io.Writer
	}{
		Reader: io.TeeReader(rw, options.DebugWriter),
		Writer: io.MultiWriter(rw, options.DebugWriter),
	}
}

func (options *Options) maxLiteralSize() int64 {
	if options.MaxLiteralSize > 0 {
		return options.MaxLiteralSize
	}
	return 64 * 1024 * 1024 // 64 MiB default
}

func (options *Options) maxFetchBufferSize() int64 {
	if options.MaxFetchBufferSize > 0 {
		return options.MaxFetchBufferSize
	}
	return 64 * 1024 * 1024
}

func (options *Options) decodeText(s string) (string, error) {
	wordDecoder := options.WordDecoder
	if wordDecoder == nil {
		wordDecoder = &mime.WordDecoder{}
	}
	out, err := wordDecoder.DecodeHeader(s)
	if err != nil {
		return s, err
	}
	return out, nil
}

func (options *Options) unilateralDataHandler() *UnilateralDataHandler {
	if options.UnilateralDataHandler == nil {
		return &UnilateralDataHandler{}
	}
	return options.UnilateralDataHandler
}

func (options *Options) tlsConfig() *tls.Config {
	if options.TLSConfig != nil {
		return options.TLSConfig.Clone()
	} else {
		return new(tls.Config)
	}
}

func (options *Options) dialer() *net.Dialer {
	if options.Dialer == nil {
		return &net.Dialer{Timeout: defaultDialTimeout}
	}
	return options.Dialer
}

// Client is an IMAP client.
//
// IMAP commands are exposed as methods. These methods will block until the
// command has been sent to the server, but won't block until the server sends
// a response. They return a command struct which can be used to wait for the
// server response. This can be used to execute multiple commands concurrently,
// however care must be taken to avoid ambiguities. See RFC 9051 section 5.5.
//
// A client can be safely used from multiple goroutines, however this doesn't
// guarantee any command ordering and is subject to the same caveats as command
// pipelining (see above). Additionally, some commands (e.g. StartTLS,
// Authenticate, Idle) block the client during their execution.
type Client struct {
	conn     net.Conn
	options  Options
	br       *bufio.Reader
	bw       *bufio.Writer
	dec      *imapwire.Decoder
	encMutex commandMutex
	// autoIdleMutex serializes starting the IDLE the client runs on its own
	// account with sending any other command. It is taken before encMutex.
	autoIdleMutex commandMutex

	greetingCh        chan struct{}
	greetingRecv      bool
	greetingErr       error
	startTLSOnConnect bool // NewStartTLS will request capabilities after the upgrade

	decCh   chan struct{}
	decErr  error
	closeCh chan struct{} // closed by cancellation to interrupt delivery and lock waits
	// Reader-owned: prevents replayed handlers from re-entering a SELECT journal.
	resolvingSelectUpdates bool

	mutex       sync.Mutex
	state       imap.ConnState
	caps        imap.CapSet
	enabled     imap.CapSet
	mailbox     *SelectedMailbox
	cmdTag      uint64
	pendingCmds []command
	contReqs    []continuationRequest
	closed      bool
	closeCalled bool  // explicit Close calls, separate from terminal cancellation
	cancelErr   error // first fatal error, published before closeCh closes; guarded by mutex
	// A reset leaves pendingCmds before its tagged response has been parsed.
	// Keep its session-reset barrier until the resulting state has been published.
	completingSessionReset *commandBase // guarded by mutex
	// selectionSeq is the seq field of the last command sent which can change
	// the selected mailbox, see isSelectionBarrier. Guarded by mutex.
	selectionSeq uint64

	// autoIdle is the IDLE command the client runs on its own account
	// (Options.AutoIdle), if any; autoIdleTimer starts it, and
	// autoIdleRefused is set once the server has refused one.
	autoIdle        *IdleCommand
	autoIdleTimer   *time.Timer
	autoIdleRefused bool
	// capsRefresh is the request for the capabilities the client has under
	// way on its own account, if any.
	capsRefresh *capsRefresh
	// awaitingResp is true while the read goroutine is parked waiting for the
	// first byte of the next response. Only then may another goroutine retune
	// the read deadline: once a response is being decoded the deadline belongs
	// to the reader, which lengthens it for literals.
	awaitingResp bool

	// fetchBuf* account for the FETCH data buffered to route responses (see
	// Options.MaxFetchBufferSize), summed over every message not yet
	// consumed. fetchBufFreed is closed, and cleared, when bytes are released.
	fetchBufMutex sync.Mutex
	fetchBufInUse int64
	fetchBufFreed chan struct{}
}

// New creates a new IMAP client.
//
// This function doesn't perform I/O.
//
// A nil options pointer is equivalent to a zero options value.
func New(conn net.Conn, options *Options) *Client {
	return newClient(conn, options, false)
}

func newClient(conn net.Conn, options *Options, startTLSOnConnect bool) *Client {
	if options == nil {
		options = &Options{}
	}

	rw := options.wrapReadWriter(conn)
	br := bufio.NewReader(rw)
	bw := bufio.NewWriter(rw)

	dec := imapwire.NewDecoder(br, imapwire.ConnSideClient)
	// Bound per-response memory against a hostile server. The counter is reset
	// at the start of each response in readResponse.
	dec.MaxSize = maxResponseSize

	client := &Client{
		conn:       conn,
		options:    *options,
		br:         br,
		bw:         bw,
		dec:        dec,
		greetingCh: make(chan struct{}),
		decCh:      make(chan struct{}),
		closeCh:    make(chan struct{}),
		state:      imap.ConnStateNone,
		enabled:    make(imap.CapSet),

		startTLSOnConnect: startTLSOnConnect,
	}
	go client.read()
	return client
}

// NewStartTLS creates a new IMAP client with STARTTLS.
//
// A nil options pointer is equivalent to a zero options value.
func NewStartTLS(conn net.Conn, options *Options) (*Client, error) {
	if options == nil {
		options = &Options{}
	}

	// A net.Conn carries no intended hostname, so unlike DialStartTLS we cannot
	// derive ServerName here. Without it crypto/tls fails the handshake closed,
	// which tends to push callers toward InsecureSkipVerify. Refuse up front with
	// actionable guidance instead, so the trust decision is never silent.
	if options.TLSConfig == nil ||
		(options.TLSConfig.ServerName == "" && !options.TLSConfig.InsecureSkipVerify) {
		return nil, fmt.Errorf("imapclient: NewStartTLS requires TLSConfig.ServerName " +
			"(use DialStartTLS to derive it from the address, or set InsecureSkipVerify to opt out)")
	}

	client := newClient(conn, options, true)
	// Preserve a BYE greeting, including its response code and text, before
	// reader shutdown can fail an attempted STARTTLS with unexpected EOF.
	if err := client.WaitGreeting(); err != nil {
		conn.Close()
		return nil, err
	}
	if err := client.startTLS(options.TLSConfig); err != nil {
		conn.Close()
		return nil, err
	}

	// Per section 7.1.4, refuse PREAUTH when using STARTTLS
	if client.State() != imap.ConnStateNotAuthenticated {
		client.Close()
		return nil, fmt.Errorf("imapclient: server sent PREAUTH on unencrypted connection")
	}

	return client, nil
}

// DialInsecure connects to an IMAP server without any encryption at all.
func DialInsecure(address string, options *Options) (*Client, error) {
	if options == nil {
		options = &Options{}
	}

	conn, err := options.dialer().Dial("tcp", address)
	if err != nil {
		return nil, err
	}
	return New(conn, options), nil
}

// DialTLS connects to an IMAP server with implicit TLS.
func DialTLS(address string, options *Options) (*Client, error) {
	if options == nil {
		options = &Options{}
	}

	tlsConfig := options.tlsConfig()
	if tlsConfig.NextProtos == nil {
		tlsConfig.NextProtos = []string{"imap"}
	}

	dialer := options.dialer()
	conn, err := tls.DialWithDialer(dialer, "tcp", address, tlsConfig)
	if err != nil {
		return nil, err
	}
	return New(conn, options), nil
}

// DialStartTLS connects to an IMAP server with STARTTLS.
func DialStartTLS(address string, options *Options) (*Client, error) {
	if options == nil {
		options = &Options{}
	}

	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}

	conn, err := options.dialer().Dial("tcp", address)
	if err != nil {
		return nil, err
	}

	tlsConfig := options.tlsConfig()
	if tlsConfig.ServerName == "" {
		tlsConfig.ServerName = host
	}
	if tlsConfig.NextProtos == nil {
		tlsConfig.NextProtos = []string{"imap"} // RFC 7817 / parity with DialTLS
	}
	newOptions := *options
	newOptions.TLSConfig = tlsConfig
	return NewStartTLS(conn, &newOptions)
}

// readTimeoutLocked returns how long to wait for the first byte of the next
// response. A command in flight means the server owes us a reply, so the
// response timeout applies; so it does before the greeting. With nothing pending, or with IDLE running -- where
// silence is expected and may last for many minutes -- the idle timeout does.
// IDLE stops running when DONE is sent (RFC 2177 section 3).
//
// c.mutex must be held.
func (c *Client) readTimeoutLocked() time.Duration {
	// The server opens with a greeting (RFC 9051 section 7.1): until it has
	// arrived a response is owed, command or not.
	select {
	case <-c.greetingCh:
	default:
		return c.options.responseTimeout()
	}

	var pending bool
	for _, cmd := range c.pendingCmds {
		if idle, ok := cmd.(*idleCommand); ok && idle.acknowledged && !idle.doneSent {
			return idleReadTimeout
		}
		if auth, ok := cmd.(*authenticateCommand); ok && auth.challengeSeq > auth.respondedSeq {
			continue
		}
		pending = true
	}
	if pending {
		return c.options.responseTimeout()
	}
	return idleReadTimeout
}

// beginAwaitResponse arms the read deadline for a wait on the next response and
// marks the reader as parked, so beginCommand may shorten the deadline if a
// command is sent while we are blocked.
func (c *Client) beginAwaitResponse() {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.awaitingResp = true
	c.setReadTimeout(c.readTimeoutLocked())
}

// endAwaitResponse marks the reader as no longer parked. From here until the
// next beginAwaitResponse the deadline is the reader's alone: readResponse and
// the literal readers move it around, and a concurrent beginCommand must not
// cut a literal short.
func (c *Client) endAwaitResponse() {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.awaitingResp = false
}

func (c *Client) setReadTimeout(dur time.Duration) {
	if dur > 0 {
		c.conn.SetReadDeadline(time.Now().Add(dur))
	} else {
		c.conn.SetReadDeadline(time.Time{})
	}
}

func (c *Client) setWriteTimeout(dur time.Duration) {
	if dur > 0 {
		c.conn.SetWriteDeadline(time.Now().Add(dur))
	} else {
		c.conn.SetWriteDeadline(time.Time{})
	}
}

func (c *Client) useQuotedUTF8() bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.useQuotedUTF8Locked()
}

func (c *Client) useQuotedUTF8Locked() bool {
	return c.enabled.Has(imap.CapIMAP4rev2) ||
		c.enabled.Has(imap.CapUTF8Accept) ||
		(len(c.caps) > 0 && !c.caps.Has(imap.CapIMAP4rev1))
}

func (c *Client) hasPendingSessionResetLocked() bool {
	if c.completingSessionReset != nil {
		return true
	}
	for _, pending := range c.pendingCmds {
		switch pending.(type) {
		case *unauthenticateCommand, *logoutCommand:
			return true
		}
	}
	return false
}

func (c *Client) useEncoderQuotedUTF8Locked() bool {
	if !c.hasPendingSessionResetLocked() &&
		(c.enabled.Has(imap.CapIMAP4rev2) || c.enabled.Has(imap.CapUTF8Accept)) {
		return true
	}
	return len(c.caps) > 0 && !c.caps.Has(imap.CapIMAP4rev1)
}

// State returns the current connection state of the client.
func (c *Client) State() imap.ConnState {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.state
}

func (c *Client) setState(state imap.ConnState) {
	c.mutex.Lock()
	if c.closed {
		c.mutex.Unlock()
		return
	}
	c.state = state
	if c.state != imap.ConnStateSelected {
		c.mailbox = nil
	}
	c.mutex.Unlock()
}

func (c *Client) setMailboxReadOnly(readOnly bool) {
	c.mutex.Lock()
	if c.state == imap.ConnStateSelected {
		c.mailbox = c.mailbox.copy()
		c.mailbox.ReadOnly = readOnly
	}
	c.mutex.Unlock()
}

// Caps returns the capabilities advertised by the server.
//
// When the server hasn't sent the capability list, this method will request it
// and block until it's received. If the capabilities cannot be fetched, nil is
// returned.
func (c *Client) Caps() imap.CapSet {
	if err := c.WaitGreeting(); err != nil {
		return nil
	}

	c.mutex.Lock()
	caps := c.caps
	c.mutex.Unlock()

	if caps != nil {
		return caps
	}

	// A request already under way answers the question: wait for it rather
	// than send another.
	c.mutex.Lock()
	refresh := c.capsRefresh
	c.mutex.Unlock()
	if refresh != nil {
		<-refresh.done
		c.mutex.Lock()
		caps = c.caps
		c.mutex.Unlock()
		if caps != nil {
			return caps
		}
	}

	capCmd := c.Capability()
	caps, err := capCmd.Wait()
	if err != nil {
		return nil
	}
	return caps
}

// capsRefresh is a CAPABILITY command the client sends on its own, after the
// capabilities it knew stopped being valid.
type capsRefresh struct {
	// seq is the command's commandBase.seq, zero until it is sent. Guarded by
	// Client.mutex.
	seq uint64
	// done is closed once the command has completed.
	done chan struct{}
}

func (c *Client) setCaps(caps imap.CapSet) {
	// If the capabilities are being reset, request the updated capabilities
	// from the server
	if caps == nil {
		c.resetCaps(nil)
		return
	}

	c.mutex.Lock()
	c.caps = caps
	quotedUTF8 := c.useQuotedUTF8Locked()
	c.dec.QuotedUTF8 = quotedUTF8
	c.mutex.Unlock()
}

// resetCaps forgets the capabilities and requests them again.
//
// after is the command whose completion made them invalid, if any, and if a
// request sent after it may stand in for a new one. A request the client has
// under way and not sent before that command asks about the state the
// command brought about: the server answers the two in order (RFC 9051
// section 5.5 rules out reordering commands when the result of one depends on
// the other). So it is not repeated.
func (c *Client) resetCaps(after command) {
	c.mutex.Lock()
	c.caps = nil
	quotedUTF8 := c.useQuotedUTF8Locked()
	c.dec.QuotedUTF8 = quotedUTF8

	if refresh := c.capsRefresh; refresh != nil && after != nil && (refresh.seq == 0 || refresh.seq > after.base().seq) {
		c.mutex.Unlock()
		return
	}
	refresh := &capsRefresh{done: make(chan struct{})}
	c.capsRefresh = refresh
	c.mutex.Unlock()

	// We need to send the CAPABILITY command in a separate goroutine:
	// resetCaps might be called with Client.encMutex locked
	go func() {
		defer close(refresh.done)
		cmd := &CapabilityCommand{refresh: refresh}
		c.beginCommand("CAPABILITY", cmd).end()
		cmd.Wait()

		c.mutex.Lock()
		if c.capsRefresh == refresh {
			c.capsRefresh = nil
		}
		c.mutex.Unlock()
	}()
}

// Mailbox returns the state of the currently selected mailbox.
//
// If there is no currently selected mailbox, nil is returned.
//
// The returned struct must not be mutated.
func (c *Client) Mailbox() *SelectedMailbox {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.mailbox
}

// Closed returns a channel that is closed when the connection is closed.
//
// This channel cannot be used to reliably determine whether a connection is healthy. If
// the underlying connection times out, the channel will be closed eventually, but not
// immediately. To check whether the connection is healthy, send a command (such as Noop).
func (c *Client) Closed() <-chan struct{} {
	return c.decCh
}

// Close immediately closes the connection and waits for command finalization.
// An already-running unilateral handler may still be returning afterwards.
func (c *Client) Close() error {
	c.mutex.Lock()
	alreadyClosed := c.closeCalled
	c.closeCalled = true
	c.mutex.Unlock()
	_, err := c.cancel(net.ErrClosed)
	if err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.ErrClosedPipe) {
		return err
	}
	<-c.decCh
	if c.decErr != nil {
		return c.decErr
	}
	if alreadyClosed {
		return net.ErrClosed
	}
	return nil
}

// beginCommand starts sending a command to the server.
//
// The command name and a space are written.
//
// The caller must call commandEncoder.end.
// awaitGreeting blocks until the server greeting has been read, or until the
// connection fails.
//
// A greeting that reported an error is not surfaced here: the caller still gets
// to write its command, which then fails through the usual paths. The point is
// only to establish ordering.
func (c *Client) awaitGreeting() {
	select {
	case <-c.greetingCh:
	case <-c.decCh:
	case <-c.closeCh:
	}
}

func (c *Client) beginCommand(name string, cmd command) *commandEncoder {
	return c.beginCommandIf(name, cmd, nil)
}

// beginCommandIf is like beginCommand, but only sends the command if check
// returns nil. Otherwise, the command fails with the error check returned.
//
// check is called with Client.mutex held. No other command can be sent between
// the call and the command. A nil check always passes.
func (c *Client) beginCommandIf(name string, cmd command, check func() error) *commandEncoder {
	// No command may be written before the greeting has been read. The greeting
	// is what says which state the connection starts in -- OK for not
	// authenticated, PREAUTH for already authenticated, BYE for refused -- so
	// composing a command ahead of it is speaking out of turn.
	//
	// It is also actively harmful. A server hardened against pre-auth plaintext
	// command injection (CVE-2011-0411 and relatives) discards whatever the
	// client sent before the session was ready, exactly so injected commands
	// cannot be replayed into the authenticated session. The command is then
	// lost and its tag is never answered. Cyrus IMAP does this, which is what
	// emersion/go-imap#600 hit: LOGIN issued straight after dialling hung.
	//
	// The read goroutine arms a read timeout for the greeting, so this wait is
	// bounded, and it unblocks early if the connection fails.
	c.awaitGreeting()

	// The IDLE the client runs on its own makes way for any command but
	// itself.
	// Until this command is among the pending ones, which keeps IDLE from
	// starting, hold off the timer that starts it: IDLE keeps the encoder
	// for as long as it runs.
	holdsAutoIdle := false
	if idle, ok := cmd.(*idleCommand); c.options.AutoIdle > 0 && (!ok || !idle.auto) {
		if !c.autoIdleMutex.LockUntil(c.closeCh) {
			return c.rejectedCommand(cmd, c.cancellationErr())
		}
		holdsAutoIdle = true
		c.stopAutoIdleLocked()
	}

	if !c.encMutex.LockUntil(c.closeCh) {
		if holdsAutoIdle {
			c.autoIdleMutex.Unlock()
		}
		return c.rejectedCommand(cmd, c.cancellationErr())
	}

	c.mutex.Lock()
	if c.closed {
		c.mutex.Unlock()
		c.encMutex.Unlock()
		if holdsAutoIdle {
			c.autoIdleMutex.Unlock()
		}
		return c.rejectedCommand(cmd, c.cancellationErr())
	}
	if check != nil {
		if err := check(); err != nil {
			c.mutex.Unlock()
			c.encMutex.Unlock()
			if holdsAutoIdle {
				c.autoIdleMutex.Unlock()
			}
			return c.rejectedCommand(cmd, err)
		}
	}

	c.cmdTag++
	tag := fmt.Sprintf("T%v", c.cmdTag)

	baseCmd := cmd.base()
	*baseCmd = commandBase{
		tag:  tag,
		name: name,
		seq:  c.cmdTag,
		done: make(chan struct{}),
	}
	if capCmd, ok := cmd.(*CapabilityCommand); ok && capCmd.refresh != nil {
		capCmd.refresh.seq = c.cmdTag
	}

	c.pendingCmds = append(c.pendingCmds, cmd)
	if isSelectionBarrier(cmd) {
		c.selectionSeq = baseCmd.seq
	}
	// The read goroutine may already be parked waiting for the next response,
	// in which case it armed its deadline before this command existed. Retune
	// it now: SetReadDeadline applies to a read that is already blocked.
	if c.awaitingResp {
		c.setReadTimeout(c.readTimeoutLocked())
	}
	quotedUTF8 := c.useEncoderQuotedUTF8Locked()
	literalMinus := c.caps.Has(imap.CapLiteralMinus)
	literalPlus := c.caps.Has(imap.CapLiteralPlus)

	c.mutex.Unlock()
	if holdsAutoIdle {
		c.autoIdleMutex.Unlock()
	}

	c.setWriteTimeout(cmdWriteTimeout)

	wireEnc := imapwire.NewEncoder(c.bw, imapwire.ConnSideClient)
	wireEnc.QuotedUTF8 = quotedUTF8
	wireEnc.LiteralMinus = literalMinus
	wireEnc.LiteralPlus = literalPlus
	wireEnc.NewContinuationRequest = func() *imapwire.ContinuationRequest {
		return c.registerContReq(cmd)
	}

	enc := &commandEncoder{
		Encoder: wireEnc,
		client:  c,
		cmd:     baseCmd,
		locked:  true,
	}
	enc.Atom(tag).SP().Atom(name)
	return enc
}

// rejectedCommand creates a private failed command, after cancellation or when
// the command must not be sent. It never enters pendingCmds and its encoder
// never touches the connection's writer.
func (c *Client) rejectedCommand(cmd command, err error) *commandEncoder {
	*cmd.base() = commandBase{done: make(chan struct{})}
	c.completeCommand(cmd, err)
	enc := imapwire.NewEncoder(bufio.NewWriter(io.Discard), imapwire.ConnSideClient)
	enc.SetError(err)
	return &commandEncoder{Encoder: enc, client: c, cmd: cmd.base()}
}

func (c *Client) deletePendingCmdByTag(tag string) command {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	for i, cmd := range c.pendingCmds {
		if cmd.base().tag == tag {
			switch cmd.(type) {
			case *unauthenticateCommand, *logoutCommand:
				c.completingSessionReset = cmd.base()
			}
			c.pendingCmds = append(c.pendingCmds[:i], c.pendingCmds[i+1:]...)
			return cmd
		}
	}
	return nil
}

func (c *Client) findPendingCmdFunc(f func(cmd command) bool) command {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	for _, cmd := range c.pendingCmds {
		if f(cmd) {
			return cmd
		}
	}
	return nil
}

func findPendingCmdByType[T command](c *Client) T {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	for _, cmd := range c.pendingCmds {
		if cmd, ok := cmd.(T); ok {
			return cmd
		}
	}

	var cmd T
	return cmd
}

func isAuthBarrier(cmd command) bool {
	switch cmd.(type) {
	case *authenticateCommand, *loginCommand, *unauthenticateCommand, *logoutCommand:
		return true
	default:
		return false
	}
}

func isSelectionBarrier(cmd command) bool {
	if isAuthBarrier(cmd) {
		return true
	}
	switch cmd.(type) {
	case *SelectCommand, *unselectCommand:
		return true
	default:
		return false
	}
}

func findPendingAuthCmdByType[T command](c *Client) T {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	for _, cmd := range c.pendingCmds {
		if isAuthBarrier(cmd) {
			var zero T
			return zero
		}
		if cmd, ok := cmd.(T); ok {
			return cmd
		}
	}

	var cmd T
	return cmd
}

func findPendingSelectedCmdByType[T command](c *Client) T {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	for _, cmd := range c.pendingCmds {
		if isSelectionBarrier(cmd) {
			var zero T
			return zero
		}
		if cmd, ok := cmd.(T); ok {
			return cmd
		}
	}

	var cmd T
	return cmd
}

func usesSelectedMailbox(name string) bool {
	switch name {
	case "NOOP", "CHECK", "IDLE", "CLOSE", "UNSELECT", "UNAUTHENTICATE", "LOGOUT",
		"ENABLE", "NOTIFY", "SELECT", "EXAMINE",
		"EXPUNGE", "UID EXPUNGE",
		"FETCH", "UID FETCH",
		"STORE", "UID STORE",
		"SEARCH", "UID SEARCH",
		"SORT", "UID SORT",
		"THREAD", "UID THREAD",
		"COPY", "UID COPY",
		"MOVE", "UID MOVE":
		return true
	default:
		return false
	}
}

func (c *Client) expectsClosedOnSwitchLocked(sel *SelectCommand) bool {
	if sel.qresync || c.enabled.Has(imap.CapQResync) || c.enabled.Has(imap.CapIMAP4rev2) {
		return true
	}
	return len(c.caps) > 0 && !c.caps.Has(imap.CapIMAP4rev1) && c.caps.Has(imap.CapIMAP4rev2)
}

func (c *Client) cmdUsesSelectedMailboxLocked(cmd command) bool {
	if usesSelectedMailbox(cmd.base().name) {
		return true
	}
	selectedName := ""
	hasSelected := c.mailbox != nil
	if hasSelected {
		selectedName = canonicalMailbox(c.mailbox.Name)
	}
	targetsSelected := func(mailbox string) bool {
		return hasSelected && canonicalMailbox(mailbox) == selectedName
	}
	switch cmd := cmd.(type) {
	case *MultiSearchCommand:
		if cmd.usesSelected {
			return true
		}
		for _, mailbox := range cmd.mailboxes {
			if targetsSelected(mailbox) {
				return true
			}
		}
		return false
	case *AppendCommand:
		return targetsSelected(cmd.mailbox)
	case *AppendCatenateCommand:
		return cmd.usesSelected || targetsSelected(cmd.mailbox)
	case *StatusCommand:
		return cmd.highestModSeq || targetsSelected(cmd.mailbox)
	case *ListCommand:
		// The server resolves the reference, pattern and hierarchy delimiter;
		// without that information, any STATUS result may describe the selection.
		return cmd.highestModSeq || cmd.returnStatus
	case *mailboxTargetCommand:
		if targetsSelected(cmd.mailbox) {
			return true
		}
		// RENAME also affects descendants. The client does not retain the
		// server's hierarchy delimiter, so a source prefix is conservatively a
		// possible ancestor, even when its next byte is not the real delimiter.
		return hasSelected && cmd.name == "RENAME" && strings.HasPrefix(selectedName, cmd.mailbox)
	case *MyRightsCommand:
		return targetsSelected(cmd.mailbox)
	case *GetACLCommand:
		return targetsSelected(cmd.mailbox)
	case *SetACLCommand:
		return targetsSelected(cmd.mailbox)
	case *DeleteACLCommand:
		return targetsSelected(cmd.mailbox)
	case *ListRightsCommand:
		return targetsSelected(cmd.mailbox)
	case *GetMetadataCommand:
		return targetsSelected(cmd.mailbox)
	case *GetQuotaRootCommand:
		return targetsSelected(cmd.mailbox)
	default:
		return false
	}
}

func (c *Client) activeSelectCmd() *SelectCommand {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	for _, cmd := range c.pendingCmds {
		if sel, ok := cmd.(*SelectCommand); ok {
			if c.state == imap.ConnStateSelected && c.mailbox != nil &&
				canonicalMailbox(c.mailbox.Name) != canonicalMailbox(sel.mailbox) &&
				len(sel.updates) == 0 && !sel.recorded && c.expectsClosedOnSwitchLocked(sel) {
				return nil
			}
			return sel
		}
		if c.state == imap.ConnStateSelected && c.cmdUsesSelectedMailboxLocked(cmd) {
			return nil
		}
		if isAuthBarrier(cmd) {
			return nil
		}
	}
	return nil
}

func (c *Client) resetPendingSelectDataLocked() {
	for _, pending := range c.pendingCmds {
		if sel, ok := pending.(*SelectCommand); ok {
			sel.data = imap.SelectData{}
			sel.recorded = false
			break
		}
	}
}

func (c *Client) completeCommand(cmd command, err error) {
	// Only the reader completes registered commands. A rejected command has
	// never been exposed to it and can be completed by its creating goroutine.
	c.mutex.Lock()
	if c.cancelErr != nil {
		err = c.cancelErr
	}
	var filtered []continuationRequest
	for _, contReq := range c.contReqs {
		if contReq.cmd != cmd.base() {
			filtered = append(filtered, contReq)
		} else {
			contReq.Cancel(err)
		}
	}
	c.contReqs = filtered
	c.mutex.Unlock()

	switch cmd := cmd.(type) {
	case *authenticateCommand, *loginCommand:
		if err == nil {
			c.setState(imap.ConnStateAuthenticated)
		}
	case *unauthenticateCommand:
		if err == nil {
			c.mutex.Lock()
			if !c.closed {
				c.state = imap.ConnStateNotAuthenticated
				c.mailbox = nil
				c.enabled = make(imap.CapSet)
				// What ENABLE allowed the server to send ends with it.
				c.dec.QuotedUTF8 = c.useQuotedUTF8Locked()
				c.resetPendingSelectDataLocked()
			}
			c.mutex.Unlock()
		}
	case *SelectCommand:
		c.discardSelectUpdates(cmd)
		var imapErr *imap.Error
		if err == nil {
			c.mutex.Lock()
			if !c.closed {
				c.state = imap.ConnStateSelected
				c.mailbox = &SelectedMailbox{
					Name:           cmd.mailbox,
					NumMessages:    cmd.data.NumMessages,
					Flags:          cmd.data.Flags,
					PermanentFlags: cmd.data.PermanentFlags,
					ReadOnly:       cmd.data.ReadOnly,
				}
			}
			c.mutex.Unlock()
		} else if errors.As(err, &imapErr) && imapErr.Type == imap.StatusResponseTypeNo {
			// RFC 3501 §6.3.1, RFC 9051 §6.3.2: a SELECT or EXAMINE refused
			// with NO leaves no mailbox selected, whether or not the server
			// sent [CLOSED]. BAD rejects the command unread, so the mailbox
			// stays selected. NO says nothing about authentication: only
			// leave the selected state.
			c.mutex.Lock()
			if c.state == imap.ConnStateSelected {
				c.state = imap.ConnStateAuthenticated
				c.mailbox = nil
				c.resetPendingSelectDataLocked()
			}
			c.mutex.Unlock()
		}
	case *unselectCommand:
		if err == nil {
			c.mutex.Lock()
			if !c.closed {
				c.state = imap.ConnStateAuthenticated
				c.mailbox = nil
				c.resetPendingSelectDataLocked()
			}
			c.mutex.Unlock()
		}
	case *logoutCommand:
		if err == nil {
			c.mutex.Lock()
			if !c.closed {
				c.state = imap.ConnStateLogout
				c.mailbox = nil
				c.enabled = make(imap.CapSet)
				// What ENABLE allowed the server to send ends with it.
				c.dec.QuotedUTF8 = c.useQuotedUTF8Locked()
				c.resetPendingSelectDataLocked()
			}
			c.mutex.Unlock()
		}
	case *ListCommand:
		if cmd.pendingData != nil {
			if deliveryErr := c.deliverListData(cmd, cmd.pendingData); deliveryErr != nil {
				err = deliveryErr
			}
			cmd.pendingData = nil
		}
		close(cmd.mailboxes)
	case *FetchCommand:
		close(cmd.msgs)
	case *ExpungeCommand:
		close(cmd.seqNums)
	}

	// Start the inactivity interval after state transitions have completed.
	c.mutex.Lock()
	if c.completingSessionReset == cmd.base() {
		c.completingSessionReset = nil
	}
	c.armAutoIdleLocked()
	c.mutex.Unlock()

	// Wait must observe the final connection state, mailbox snapshot and
	// closed result channels when it returns.
	base := cmd.base()
	base.err = err
	close(base.done)
}

// errCommandCompleted is why a command the server has already answered
// cannot send a literal.
var errCommandCompleted = errors.New("imapclient: the server answered the command before its literal was sent")

// isPendingLocked reports whether cmd is among the commands the server has
// not answered yet.
func (c *Client) isPendingLocked(cmd command) bool {
	for _, pending := range c.pendingCmds {
		if pending.base() == cmd.base() {
			return true
		}
	}
	return false
}

func (c *Client) registerContReq(cmd command) *imapwire.ContinuationRequest {
	contReq := imapwire.NewContinuationRequest()

	c.mutex.Lock()
	if c.cancelErr != nil {
		contReq.Cancel(c.cancelErr)
		c.mutex.Unlock()
		return contReq
	}
	// A command the server has answered gets no continuation request, but
	// one registered for it would take the next command's: completeCommand
	// cancels only those registered before. This happens to a command with
	// several literals once the server refuses one (issue #164).
	if !c.isPendingLocked(cmd) {
		contReq.Cancel(errCommandCompleted)
		c.mutex.Unlock()
		return contReq
	}
	c.contReqs = append(c.contReqs, continuationRequest{
		ContinuationRequest: contReq,
		cmd:                 cmd.base(),
	})
	c.mutex.Unlock()

	return contReq
}

// cancel interrupts transport, deliveries, continuations, and command lock
// acquisition. It never closes result channels or mutates command results.
func (c *Client) cancel(err error) (first bool, closeErr error) {
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	c.mutex.Lock()
	first = !c.closed
	if first {
		c.closed = true
		c.cancelErr = err
		c.state = imap.ConnStateLogout
		c.mailbox = nil
		if c.autoIdleTimer != nil {
			c.autoIdleTimer.Stop()
		}
		for _, req := range c.contReqs {
			req.Cancel(err)
		}
		c.contReqs = nil
		close(c.closeCh)
	}
	c.mutex.Unlock()
	return first, c.conn.Close()
}

func (c *Client) cancellationErr() error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.cancelErr != nil {
		return c.cancelErr
	}
	return net.ErrClosed
}

func (c *Client) closeWithError(err error) {
	c.cancel(err)
}

// read continuously reads data coming from the server.
//
// All the data is decoded in the read goroutine, then dispatched via channels
// to pending commands.
func (c *Client) read() {
	defer close(c.decCh)
	defer func() {
		panicked := false
		if v := recover(); v != nil {
			panicked = true
			c.decErr = fmt.Errorf("imapclient: panic reading response: %v\n%s", v, debug.Stack())
		}
		cmdErr := c.decErr
		if cmdErr == nil {
			cmdErr = io.ErrUnexpectedEOF
		}
		readerCanceled, _ := c.cancel(cmdErr)
		if !panicked {
			cmdErr = c.cancellationErr()
			// Keep a clean EOF (e.g. after LOGOUT) clean for Close. Pending
			// commands still fail with unexpected EOF. Explicit Close is also
			// successful, while a writer's fatal error remains observable.
			if errors.Is(cmdErr, net.ErrClosed) || (readerCanceled && c.decErr == nil) {
				c.decErr = nil
			} else {
				c.decErr = cmdErr
			}
		}
		c.mutex.Lock()
		pending := c.pendingCmds
		c.pendingCmds = nil
		c.mutex.Unlock()
		for _, cmd := range pending {
			c.completeCommand(cmd, cmdErr)
		}
	}()

	c.setReadTimeout(c.options.responseTimeout()) // We're waiting for the greeting
	for {
		select {
		case <-c.closeCh:
			return
		default:
		}
		// Arm the deadline for the wait that is about to happen. dec.EOF blocks
		// until the first byte of the next response arrives, so this is where a
		// server that has gone silent must be caught.
		c.beginAwaitResponse()

		// Ignore net.ErrClosed here, because we also call conn.Close in c.Close
		if c.dec.EOF() || errors.Is(c.dec.Err(), net.ErrClosed) || errors.Is(c.dec.Err(), io.ErrClosedPipe) {
			c.endAwaitResponse()
			break
		}
		c.endAwaitResponse()

		if err := c.readResponse(); err != nil {
			c.decErr = err
			break
		}
		if c.greetingErr != nil {
			break
		}
	}
}

func (c *Client) readResponse() error {
	// The read loop re-arms the deadline for the next wait, so there is nothing
	// to restore on the way out.
	c.setReadTimeout(c.options.responseTimeout())

	// Apply the MaxSize budget per response rather than cumulatively.
	c.dec.ResetCount()

	if c.dec.Special('+') {
		if err := c.readContinueReq(); err != nil {
			return fmt.Errorf("in continue-req: %w", err)
		}
		return nil
	}

	var tag, typ string
	if !c.dec.Expect(c.dec.Special('*') || c.dec.Atom(&tag), "'*' or atom") {
		return fmt.Errorf("in response: cannot read tag: %w", c.dec.Err())
	}
	if !c.dec.ExpectSP() {
		return fmt.Errorf("in response: %w", c.dec.Err())
	}
	if !c.dec.ExpectAtom(&typ) {
		return fmt.Errorf("in response: cannot read type: %w", c.dec.Err())
	}

	// Change typ to uppercase, as it's case-insensitive
	typ = imapwire.ToUpperASCII(typ)

	var (
		token    string
		err      error
		startTLS *startTLSCommand
	)
	if tag != "" {
		token = "response-tagged"
		startTLS, err = c.readResponseTagged(tag, typ)
	} else {
		token = "response-data"
		err = c.readResponseData(typ)
	}
	if err != nil {
		return fmt.Errorf("in %v: %w", token, err)
	}

	if !c.dec.ExpectCRLF() {
		return fmt.Errorf("in response: %w", c.dec.Err())
	}

	if startTLS != nil {
		c.upgradeStartTLS(startTLS)
	}

	return nil
}

func (c *Client) readContinueReq() error {
	var text string
	if c.dec.SP() {
		c.dec.Text(&text)
	}
	if !c.dec.ExpectCRLF() {
		return c.dec.Err()
	}

	var contReq *imapwire.ContinuationRequest
	c.mutex.Lock()
	if len(c.contReqs) > 0 {
		entry := c.contReqs[0]
		contReq = entry.ContinuationRequest
		c.contReqs = append(c.contReqs[:0], c.contReqs[1:]...)
		for _, pending := range c.pendingCmds {
			if auth, ok := pending.(*authenticateCommand); ok && auth.base() == entry.cmd {
				auth.challengeSeq++
				break
			}
		}
	}
	c.mutex.Unlock()

	if contReq == nil {
		return fmt.Errorf("received unmatched continuation request")
	}

	contReq.Done(text)
	return nil
}

func (c *Client) readResponseTagged(tag, typ string) (startTLS *startTLSCommand, err error) {
	cmd := c.deletePendingCmdByTag(tag)
	if cmd == nil {
		return nil, fmt.Errorf("received tagged response with unknown tag %q", tag)
	}

	// We've removed the command from the pending queue above. Make sure we
	// don't stall it on an error or a panic. This is still the reader, so it
	// retains exclusive ownership of publishing the command's results.
	defer func() {
		if v := recover(); v != nil {
			panicErr := fmt.Errorf("imapclient: panic reading tagged response: %v\n%s", v, debug.Stack())
			c.cancel(panicErr)
			if _, completed := cmd.base().poll(); !completed {
				c.completeCommand(cmd, panicErr)
			}
			panic(v)
		}
		if _, completed := cmd.base().poll(); err != nil && !completed {
			c.completeCommand(cmd, err)
		}
	}()

	// Some servers don't provide a text even if the RFC requires it,
	// see #500 and #502
	hasSP := c.dec.SP()

	var code, text string
	var responseTextRead bool
	// See the matching comment in readResponseData: a code we cannot parse is
	// skipped like one we do not recognise, rather than failing the connection.
	var malformedCode bool
	if hasSP && c.dec.Special('[') { // resp-text-code
		if !c.dec.ExpectAtom(&code) {
			return nil, fmt.Errorf("in resp-text-code: %w", c.dec.Err())
		}
		code = imapwire.ToUpperASCII(code)
		switch code {
		case "CAPABILITY": // capability-data
			caps, ok, err := readRespCodeCapabilities(c.dec)
			if err != nil {
				return nil, fmt.Errorf("in capability-data: %w", err)
			}
			if !ok {
				malformedCode = true
				break
			}
			// STARTTLS's OK is the last response sent in the clear: what it
			// says is discarded with the rest once TLS has started (below).
			if _, ok := cmd.(*startTLSCommand); !ok || typ != "OK" {
				c.setCaps(caps)
			}
		case "METADATA": // METADATA response codes with size parameter
			var subCode string
			if !c.dec.SP() || !c.dec.Atom(&subCode) {
				malformedCode = true
				break
			}
			switch imapwire.ToUpperASCII(subCode) {
			case "LONGENTRIES", "MAXSIZE":
				var size uint32
				if !c.dec.SP() || !c.dec.Number(&size) || !c.dec.NextByteIs(']') {
					malformedCode = true
					break
				}
				if cmd, ok := cmd.(*GetMetadataCommand); ok {
					if cmd.data.ResponseCodeData == nil {
						cmd.data.ResponseCodeData = &imap.MetadataResponseCodeData{}
					}
					cmd.data.ResponseCodeData.Size = size
				}
			case "TOOMANY", "NOPRIVATE":
				if !c.dec.NextByteIs(']') {
					malformedCode = true
				}
			default:
				malformedCode = true
			}
		case "APPENDUID":
			var (
				uidValidity uint32
				uidNum      uint32
			)
			if !c.dec.SP() || !c.dec.Number(&uidValidity) || uidValidity == 0 || !c.dec.SP() || !c.dec.Number(&uidNum) || uidNum == 0 || !c.dec.NextByteIs(']') {
				malformedCode = true
				break
			}
			switch cmd := cmd.(type) {
			case *AppendCommand:
				cmd.data.UID = imap.UID(uidNum)
				cmd.data.UIDValidity = uidValidity
			case *AppendCatenateCommand:
				cmd.data.UID = imap.UID(uidNum)
				cmd.data.UIDValidity = uidValidity
			}
		case "COPYUID":
			if !c.dec.Special(' ') {
				malformedCode = true
				break
			}
			data, err := readRespCodeCopyUID(c.dec)
			if err != nil {
				return nil, fmt.Errorf("in resp-code-copy: %w", err)
			}
			if data.UIDValidity == 0 || !c.dec.NextByteIs(']') {
				malformedCode = true
				break
			}
			switch cmd := cmd.(type) {
			case *CopyCommand:
				cmd.data = data
			case *MoveCommand:
				// This can happen when Client.Move falls back to COPY +
				// STORE + EXPUNGE
				cmd.data = MoveData(data)
			}
		case "PERMANENTFLAGS": // RFC 9051 §7.1
			flags, tailText, ok, err := readRespCodePermanentFlags(c.dec)
			if err != nil {
				return nil, fmt.Errorf("in resp-text: %w", err)
			}
			text, responseTextRead = tailText, true
			if !ok {
				code = ""
				break
			}
			if flags == nil {
				flags = []imap.Flag{}
			}
			if cmd, ok := cmd.(*SelectCommand); ok {
				cmd.data.PermanentFlags = flags
			} else if c.State() == imap.ConnStateSelected {
				// The reply to a command sent before a pending SELECT is about
				// the mailbox still selected, not the one being opened.
				if err := c.deferSelectUpdate(c.activeSelectCmd(), false, func() error {
					return c.updateMailbox(&UnilateralDataMailbox{PermanentFlags: flags})
				}, nil); err != nil {
					return nil, err
				}
			}
		case "READ-ONLY", "READ-WRITE": // RFC 9051 §7.1
			if !c.dec.NextByteIs(']') {
				malformedCode = true
				break
			}
			readOnly := code == "READ-ONLY"
			if cmd, ok := cmd.(*SelectCommand); ok {
				cmd.data.ReadOnly = readOnly
			} else {
				if err := c.deferSelectUpdate(c.activeSelectCmd(), false, func() error {
					c.setMailboxReadOnly(readOnly)
					return nil
				}, nil); err != nil {
					return nil, err
				}
			}
		case "MODIFIED": // RFC 7162 §3.1.3: conditional STORE UNCHANGEDSINCE failures
			modified, ok := readRespCodeModified(c.dec, cmd)
			if !ok {
				malformedCode = true
				break
			}
			if cmd, ok := cmd.(*FetchCommand); ok && cmd.conditionalStore {
				cmd.modified = modified
			}
		default: // [SP 1*<any TEXT-CHAR except "]">]
			if c.dec.SP() {
				c.dec.DiscardUntilByte(']')
			}
		}
		if !responseTextRead {
			if malformedCode {
				c.dec.DiscardUntilByte(']')
				code = ""
			}
			if !c.dec.ExpectSpecial(']') {
				return nil, fmt.Errorf("in resp-text: %w", c.dec.Err())
			}
			hasSP = c.dec.SP()
		}
	}
	if !responseTextRead && hasSP && !c.dec.ExpectText(&text) {
		return nil, fmt.Errorf("in resp-text: %w", c.dec.Err())
	}

	var cmdErr error
	switch typ {
	case "OK":
		// nothing to do
	case "NO", "BAD":
		cmdErr = &imap.Error{
			Type: imap.StatusResponseType(typ),
			Code: imap.ResponseCode(code),
			Text: text,
		}
	default:
		return nil, fmt.Errorf("in resp-cond-state: expected OK, NO or BAD status condition, but got %v", typ)
	}

	if cmd, ok := cmd.(*startTLSCommand); ok && cmdErr == nil {
		startTLS = cmd
		// RFC 9051 §6.2.1: "Once TLS has been started, the client MUST
		// discard cached information about server capabilities". The
		// Capability refresh waits for STARTTLS, which holds the command
		// lock until the handshake is done, so it goes over TLS. A request
		// still waiting to send can satisfy the refresh without duplication.
		c.resetCaps(cmd)
	}

	if cmdErr == nil && code != "CAPABILITY" {
		switch cmd := cmd.(type) {
		case *loginCommand:
			// These commands invalidate the capabilities, unless the
			// server sent the new ones along; see handleCapability.
			if cmd.caps != nil {
				c.setCaps(cmd.caps)
			} else {
				c.resetCaps(cmd)
			}
		case *authenticateCommand:
			if cmd.caps != nil {
				c.setCaps(cmd.caps)
			} else {
				c.resetCaps(cmd)
			}
		case *unauthenticateCommand:
			// So does this. What is known must not outlive the change of
			// user: always ask anew. (STARTTLS has asked already, above.)
			c.setCaps(nil)
		}
	}
	// Waiters may immediately ask for capabilities in the new state. Publish
	// their invalidation (and the refresh to await) before completing LOGIN or
	// AUTHENTICATE, just as completeCommand publishes the connection state.
	if sel, ok := cmd.(*SelectCommand); ok {
		replay := cmdErr != nil && c.State() == imap.ConnStateSelected
		if err := c.resolveSelectUpdates(sel, replay); err != nil {
			return nil, err
		}
	}
	c.completeCommand(cmd, cmdErr)

	return startTLS, nil
}

func (c *Client) readResponseData(typ string) error {
	// number SP ("EXISTS" / "RECENT" / "FETCH" / "EXPUNGE")
	var num uint32
	if typ[0] >= '0' && typ[0] <= '9' {
		v, err := strconv.ParseUint(typ, 10, 32)
		if err != nil {
			return err
		}

		num = uint32(v)
		if !c.dec.ExpectSP() || !c.dec.ExpectAtom(&typ) {
			return c.dec.Err()
		}
	}

	// All response type are case insensitive
	switch imapwire.ToUpperASCII(typ) {
	case "OK", "PREAUTH", "NO", "BAD", "BYE": // resp-cond-state / resp-cond-bye / resp-cond-auth
		// Some servers don't provide a text even if the RFC requires it,
		// see #500 and #502
		hasSP := c.dec.SP()

		var code, text string
		var responseTextRead bool
		// malformedCode is set when a code we recognise carries an argument we
		// cannot parse. Rather than failing the connection over advisory
		// metadata, we skip the code exactly as we skip an unknown one: RFC 9051
		// Section 7.1 already requires clients to ignore codes they do not
		// recognise, and a code that will not parse is no more usable than one
		// we have never heard of. Servers do get this wrong -- dynadot sends a
		// millisecond timestamp as UIDVALIDITY, which does not fit the 32 bits
		// RFC 9051 gives it, and that alone made the server unusable.
		// See https://github.com/emersion/go-imap/issues/612
		var malformedCode bool
		if hasSP && c.dec.Special('[') { // resp-text-code
			if !c.dec.ExpectAtom(&code) {
				return fmt.Errorf("in resp-text-code: %w", c.dec.Err())
			}
			code = imapwire.ToUpperASCII(code)
			switch code {
			case "CAPABILITY": // capability-data
				caps, ok, err := readRespCodeCapabilities(c.dec)
				if err != nil {
					return fmt.Errorf("in capability-data: %w", err)
				}
				if !ok {
					malformedCode = true
					break
				}
				c.setCaps(caps)
			case "PERMANENTFLAGS":
				flags, tailText, ok, err := readRespCodePermanentFlags(c.dec)
				if err != nil {
					return fmt.Errorf("in resp-text: %w", err)
				}
				text, responseTextRead = tailText, true
				if !ok {
					code = ""
					break
				}
				if c.ignoresMailboxData() {
					break
				}
				if flags == nil {
					flags = []imap.Flag{}
				}

				if cmd := c.activeSelectCmd(); cmd != nil {
					cmd.data.PermanentFlags = flags
					if err := c.deferSelectUpdate(cmd, true, func() error {
						return c.updateMailbox(&UnilateralDataMailbox{PermanentFlags: flags})
					}, nil); err != nil {
						return err
					}
				} else if err := c.updateMailbox(&UnilateralDataMailbox{PermanentFlags: flags}); err != nil {
					return err
				}
			case "READ-ONLY", "READ-WRITE":
				if !c.dec.NextByteIs(']') {
					malformedCode = true
					break
				}
				// RFC 9051 §7.1: besides answering SELECT, these report that the
				// access to the selected mailbox has changed.
				readOnly := code == "READ-ONLY"

				if cmd := c.activeSelectCmd(); cmd != nil {
					cmd.data.ReadOnly = readOnly
					if err := c.deferSelectUpdate(cmd, true, func() error {
						c.setMailboxReadOnly(readOnly)
						return nil
					}, nil); err != nil {
						return err
					}
				} else {
					c.setMailboxReadOnly(readOnly)
				}
			case "UIDNEXT":
				var num uint32
				if !c.dec.SP() || !c.dec.Number(&num) || num == 0 || !c.dec.NextByteIs(']') {
					malformedCode = true
					break
				}
				if cmd := c.activeSelectCmd(); cmd != nil {
					cmd.data.UIDNext = imap.UID(num)
					cmd.recorded = true
				}
			case "UIDVALIDITY":
				var uidValidity uint32
				if !c.dec.SP() || !c.dec.Number(&uidValidity) || uidValidity == 0 || !c.dec.NextByteIs(']') {
					malformedCode = true
					break
				}
				if cmd := c.activeSelectCmd(); cmd != nil {
					cmd.data.UIDValidity = uidValidity
					cmd.recorded = true
				}
			case "COPYUID":
				if !c.dec.Special(' ') {
					malformedCode = true
					break
				}
				data, err := readRespCodeCopyUID(c.dec)
				if err != nil {
					return fmt.Errorf("in resp-code-copy: %w", err)
				}
				if data.UIDValidity == 0 || !c.dec.NextByteIs(']') {
					malformedCode = true
					break
				}
				pending := c.findPendingCmdFunc(func(cmd command) bool {
					if isSelectionBarrier(cmd) {
						return true
					}
					if move, ok := cmd.(*MoveCommand); ok {
						// The fallback receives COPYUID on the tagged COPY reply.
						// Only native MOVE owns an untagged COPYUID.
						return move.name == "MOVE" || move.name == "UID MOVE"
					}
					return false
				})
				if cmd, ok := pending.(*MoveCommand); ok {
					cmd.data = MoveData(data)
				}
			case "HIGHESTMODSEQ":
				var modSeq uint64
				if !c.dec.SP() || !c.dec.ModSeq(&modSeq) || !c.dec.NextByteIs(']') {
					malformedCode = true
					break
				}
				// Independent commands may complete out of order, so SELECT
				// need not be the oldest pending command. CLOSED below clears
				// provisional data that belonged to the previous mailbox.
				if cmd := c.activeSelectCmd(); cmd != nil {
					cmd.data.HighestModSeq = modSeq
					cmd.recorded = true
				}
			case "NOMODSEQ":
				if !c.dec.NextByteIs(']') {
					malformedCode = true
					break
				}
				if cmd := c.activeSelectCmd(); cmd != nil {
					cmd.data.HighestModSeq = 0
					cmd.recorded = true
				}
			case "NOTIFICATIONOVERFLOW":
				if !c.dec.NextByteIs(']') {
					malformedCode = true
					break
				}
				if handler := c.options.unilateralDataHandler().NotificationOverflow; handler != nil && !c.ignoresUnsolicitedData() {
					if err := c.runUnilateralHandler(func() { handler() }); err != nil {
						return err
					}
				}
			case "CLOSED":
				if !c.dec.NextByteIs(']') {
					malformedCode = true
				}
			default: // [SP 1*<any TEXT-CHAR except "]">]
				if c.dec.SP() {
					c.dec.DiscardUntilByte(']')
				}
			}
			if !responseTextRead {
				if malformedCode {
					// Drop whatever is left of the code and forget its name, so it
					// is reported the same as any code we do not act on.
					c.dec.DiscardUntilByte(']')
					code = ""
				}
				if !c.dec.ExpectSpecial(']') {
					return fmt.Errorf("in resp-text: %w", c.dec.Err())
				}
				hasSP = c.dec.SP()
			}
		}

		if !responseTextRead && hasSP && !c.dec.ExpectText(&text) {
			return fmt.Errorf("in resp-text: %w", c.dec.Err())
		}

		// CLOSED ends a selection; it cannot authenticate an unauthenticated
		// connection (and thereby admit unsolicited LIST/STATUS data). All
		// responses before CLOSED belong to the closing mailbox (RFC 7162
		// §3.2.11), so discard any provisional SelectData recorded before it.
		if code == "CLOSED" && c.State() == imap.ConnStateSelected {
			if cmd := c.activeSelectCmd(); cmd != nil {
				if err := c.resolveSelectUpdates(cmd, true); err != nil {
					return err
				}
			}
			c.mutex.Lock()
			if !c.closed {
				c.state = imap.ConnStateAuthenticated
				c.mailbox = nil
				c.resetPendingSelectDataLocked()
			}
			c.mutex.Unlock()
		}

		if !c.greetingRecv {
			switch typ {
			case "OK":
				c.setState(imap.ConnStateNotAuthenticated)
			case "PREAUTH":
				c.setState(imap.ConnStateAuthenticated)
			default:
				c.setState(imap.ConnStateLogout)
				c.greetingErr = &imap.Error{
					Type: imap.StatusResponseType(typ),
					Code: imap.ResponseCode(code),
					Text: text,
				}
			}
			c.greetingRecv = true
			// STARTTLS has its own post-handshake refresh. An initial
			// CAPABILITY here could reach the wire before STARTTLS.
			if c.greetingErr == nil && code != "CAPABILITY" && !c.startTLSOnConnect {
				c.setCaps(nil) // request initial capabilities
			}
			close(c.greetingCh)
			c.mutex.Lock()
			c.armAutoIdleLocked()
			c.mutex.Unlock()
		}
	case "ID":
		return c.handleID()
	case "CAPABILITY":
		return c.handleCapability()
	case "ENABLED":
		return c.handleEnabled()
	case "NAMESPACE":
		if !c.dec.ExpectSP() {
			return c.dec.Err()
		}
		return c.handleNamespace()
	case "FLAGS":
		if !c.dec.ExpectSP() {
			return c.dec.Err()
		}
		return c.handleFlags()
	case "EXISTS":
		return c.handleExists(num)
	case "RECENT":
		// ignore
	case "LIST":
		if !c.dec.ExpectSP() {
			return c.dec.Err()
		}
		return c.handleList()
	case "LSUB":
		if !c.dec.ExpectSP() {
			return c.dec.Err()
		}
		return c.handleLsub()
	case "STATUS":
		if !c.dec.ExpectSP() {
			return c.dec.Err()
		}
		return c.handleStatus()
	case "FETCH":
		if !c.dec.ExpectSP() {
			return c.dec.Err()
		}
		return c.handleFetch(num)
	case "EXPUNGE":
		return c.handleExpunge(num)
	case "VANISHED":
		if !c.dec.ExpectSP() {
			return c.dec.Err()
		}
		return c.handleVanished()
	case "SEARCH":
		return c.handleSearch()
	case "ESEARCH":
		return c.handleESearch()
	case "SORT":
		return c.handleSort()
	case "ESORT":
		return c.handleESort()
	case "THREAD":
		return c.handleThread()
	case "METADATA":
		if !c.dec.ExpectSP() {
			return c.dec.Err()
		}
		return c.handleMetadata()
	case "QUOTA":
		if !c.dec.ExpectSP() {
			return c.dec.Err()
		}
		return c.handleQuota()
	case "QUOTAROOT":
		if !c.dec.ExpectSP() {
			return c.dec.Err()
		}
		return c.handleQuotaRoot()
	case "MYRIGHTS":
		if !c.dec.ExpectSP() {
			return c.dec.Err()
		}
		return c.handleMyRights()
	case "ACL":
		if !c.dec.ExpectSP() {
			return c.dec.Err()
		}
		return c.handleGetACL()
	case "LISTRIGHTS":
		if !c.dec.ExpectSP() {
			return c.dec.Err()
		}
		return c.handleListRights()
	default:
		return fmt.Errorf("unsupported response type %q", typ)
	}

	return nil
}

func (c *Client) handleVanished() error {
	var data imap.VanishedData
	if c.dec.Special('(') {
		var tag string
		if !c.dec.ExpectAtom(&tag) || !c.dec.ExpectSpecial(')') {
			return c.dec.Err()
		}
		if !imapwire.EqualFoldASCII(tag, "EARLIER") {
			return fmt.Errorf("in VANISHED: expected EARLIER modifier, got %q", tag)
		}
		data.Earlier = true
		// A SP separates the "(EARLIER)" group from the UID set. The SP after
		// the VANISHED atom itself was already consumed by the response
		// dispatcher, so only expect this one when the paren group is present.
		if !c.dec.ExpectSP() {
			return c.dec.Err()
		}
	}

	if !c.dec.ExpectUIDSet(&data.UIDs) {
		return c.dec.Err()
	}
	if c.ignoresMailboxData() {
		return nil
	}

	cmd := c.activeSelectCmd()

	// Live removals affect both the pending selection's count and, if this
	// response belongs to the old selection, its snapshot at replay time.
	var removed uint64
	if !data.Earlier && !data.UIDs.Dynamic() {
		removed = data.UIDs.Cardinality()
		if cmd != nil {
			cmd.data.NumMessages -= uint32(min(removed, uint64(cmd.data.NumMessages)))
		}
	}
	provisional := cmd != nil && cmd.qresync && data.Earlier
	if provisional {
		cmd.data.Vanished = append(cmd.data.Vanished, data.UIDs...)
	}
	return c.deferSelectUpdate(cmd, provisional, func() error {
		if removed != 0 {
			c.mutex.Lock()
			if c.state == imap.ConnStateSelected {
				c.mailbox = c.mailbox.copy()
				c.mailbox.NumMessages -= uint32(min(removed, uint64(c.mailbox.NumMessages)))
			}
			c.mutex.Unlock()
		}
		if handler := c.options.unilateralDataHandler().Vanished; handler != nil {
			return c.runUnilateralHandler(func() { handler(&data) })
		}
		return nil
	}, nil)
}

// WaitGreeting waits for the server's initial greeting.
func (c *Client) WaitGreeting() error {
	select {
	case <-c.greetingCh:
		return c.greetingErr
	case <-c.decCh:
		// The reader may already have closed both channels. In that case
		// the greeting still determines the result.
		if c.greetingRecv {
			return c.greetingErr
		}
		if c.decErr != nil {
			return fmt.Errorf("got error before greeting: %w", c.decErr)
		}
		return fmt.Errorf("connection closed before greeting")
	}
}

// Noop sends a NOOP command.
func (c *Client) Noop() *Command {
	cmd := &Command{}
	c.beginCommand("NOOP", cmd).end()
	return cmd
}

// Logout sends a LOGOUT command.
//
// This command informs the server that the client is done with the connection.
func (c *Client) Logout() *Command {
	cmd := &logoutCommand{}
	c.beginCommand("LOGOUT", cmd).end()
	return &cmd.Command
}

// Login sends a LOGIN command.
func (c *Client) Login(username, password string) *Command {
	cmd := &loginCommand{}
	enc := c.beginCommand("LOGIN", cmd)
	enc.SP().String(username).SP().String(password)
	enc.end()
	return &cmd.Command
}

type mailboxTargetCommand struct {
	Command
	mailbox string
}

// Delete sends a DELETE command.
func (c *Client) Delete(mailbox string) *Command {
	cmd := &mailboxTargetCommand{mailbox: canonicalMailbox(mailbox)}
	enc := c.beginCommand("DELETE", cmd)
	enc.SP().Mailbox(mailbox)
	enc.end()
	return &cmd.Command
}

// Rename sends a RENAME command.
//
// A nil options pointer is equivalent to a zero options value.
func (c *Client) Rename(mailbox, newName string, options *imap.RenameOptions) *Command {
	cmd := &mailboxTargetCommand{mailbox: canonicalMailbox(mailbox)}
	enc := c.beginCommand("RENAME", cmd)
	enc.SP().Mailbox(mailbox).SP().Mailbox(newName)
	enc.end()
	return &cmd.Command
}

// Subscribe sends a SUBSCRIBE command.
func (c *Client) Subscribe(mailbox string) *Command {
	cmd := &mailboxTargetCommand{mailbox: canonicalMailbox(mailbox)}
	enc := c.beginCommand("SUBSCRIBE", cmd)
	enc.SP().Mailbox(mailbox)
	enc.end()
	return &cmd.Command
}

// Unsubscribe sends an UNSUBSCRIBE command.
func (c *Client) Unsubscribe(mailbox string) *Command {
	cmd := &mailboxTargetCommand{mailbox: canonicalMailbox(mailbox)}
	enc := c.beginCommand("UNSUBSCRIBE", cmd)
	enc.SP().Mailbox(mailbox)
	enc.end()
	return &cmd.Command
}

func uidCmdName(name string, kind imapwire.NumKind) string {
	switch kind {
	case imapwire.NumKindSeq:
		return name
	case imapwire.NumKindUID:
		return "UID " + name
	default:
		panic("imapclient: invalid imapwire.NumKind")
	}
}

type commandEncoder struct {
	*imapwire.Encoder
	client *Client
	cmd    *commandBase
	locked bool // owns encMutex and the connection's buffered writer
}

// end ends an outgoing command.
//
// A CRLF is written, the encoder is flushed and its lock is released.
func (ce *commandEncoder) end() {
	if ce.Encoder != nil {
		ce.flush()
	}
	if ce.locked {
		ce.client.setWriteTimeout(0)
		ce.client.encMutex.Unlock()
		ce.locked = false
	}
}

// flush sends an outgoing command, but keeps the encoder lock.
//
// A CRLF is written and the encoder is flushed. Callers must call
// commandEncoder.end to release the lock.
func (ce *commandEncoder) flush() {
	if ce.Encoder.Refused() {
		// The server answered the command in place of the continuation
		// request for one of its literals (RFC 9051 section 4.3). That ends
		// the command, at the CRLF which followed the literal's size: there
		// is nothing to add, and no reason to give up on the connection.
		ce.Encoder = nil
		return
	}
	// A rejected command isn't sent: its error says nothing about the connection.
	if err := ce.Encoder.CRLF(); err != nil && ce.locked {
		// TODO: consider stashing the error in Client to return it in future
		// calls
		ce.client.closeWithError(err)
	}
	ce.Encoder = nil
}

// Literal encodes a literal.
func (ce *commandEncoder) Literal(size int64) io.WriteCloser {
	return ce.literal(size, false)
}

// Literal8 encodes a literal8 (RFC 3516).
func (ce *commandEncoder) Literal8(size int64) io.WriteCloser {
	return ce.literal(size, true)
}

func (ce *commandEncoder) literal(size int64, binary bool) io.WriteCloser {
	var contReq *imapwire.ContinuationRequest
	ce.client.mutex.Lock()
	hasCapLiteralMinus := ce.client.caps.Has(imap.CapLiteralMinus)
	ce.client.mutex.Unlock()
	if size > 4096 || !hasCapLiteralMinus {
		contReq = ce.client.registerContReq(ce.cmd)
	}
	ce.client.setWriteTimeout(literalWriteTimeout)
	var wc io.WriteCloser
	if binary {
		wc = ce.Encoder.Literal8(size, contReq)
	} else {
		wc = ce.Encoder.Literal(size, contReq)
	}
	return literalWriter{
		WriteCloser: wc,
		client:      ce.client,
	}
}

type literalWriter struct {
	io.WriteCloser
	client *Client
}

func (lw literalWriter) Close() error {
	lw.client.setWriteTimeout(cmdWriteTimeout)
	return lw.WriteCloser.Close()
}

// continuationRequest is a pending continuation request.
type continuationRequest struct {
	*imapwire.ContinuationRequest
	cmd *commandBase
}

// UnilateralDataMailbox describes a mailbox status update.
//
// If a field is nil, it hasn't changed.
type UnilateralDataMailbox struct {
	NumMessages    *uint32
	Flags          []imap.Flag
	PermanentFlags []imap.Flag
}

// UnilateralDataHandler handles unilateral data.
//
// The Fetch handler is invoked in a separate goroutine. Reading further
// responses can wait for it to consume message data or return. Other handlers
// are ordered with response processing: the reader waits for each handler
// before reading another response. Closing the client releases that wait; an
// already-running handler may still be returning when Close finishes.
//
// A handler must not wait for a command (Wait, Collect and the like): the
// reader waits for the handler before it can read the reply, so cancellation
// is required to break that cycle. Send commands from another goroutine.
//
// If the caller intends to perform slow operations in any handler, a buffered
// channel and a separate goroutine should be used. For Fetch, collect or copy
// the needed data inside the callback and pass that data to the worker.
//
// These handlers are important when using the IDLE or NOTIFY commands, as the
// server will send unsolicited STATUS, FETCH, and EXPUNGE responses for
// mailbox events.
//
// See Options.UnilateralDataHandler.
type UnilateralDataHandler struct {
	Expunge func(seqNum uint32)
	Mailbox func(data *UnilateralDataMailbox)

	// Fetch is called for an unsolicited FETCH response, such as the flag
	// update a NOTIFY FlagChange event produces for the selected mailbox
	// (RFC 5465 §5.1).
	//
	// The message and its literal readers are valid only during the callback.
	// Any unread data is discarded after it returns. Used afterwards, Next
	// returns nil and Collect and the literal readers return an error. For
	// asynchronous work, call msg.Collect inside the callback and pass the
	// resulting buffer to the worker instead of handing off msg or its literal
	// readers.
	//
	// One case is not routed here: a FETCH command is in flight and the
	// notification concerns a message inside its set. Nothing distinguishes
	// the two at the point the response must be attributed — the data items
	// have not been read yet, and FLAGS legitimately accompany a command's own
	// data (a FETCH that implicitly sets \Seen reports the new flags the same
	// way) — so the notification is attributed to the command. The cost is
	// real: that message's buffer then holds the notification's items instead
	// of the requested ones, and the command's own response for it, arriving
	// afterwards, is treated as unsolicited and reaches this handler instead.
	// A client that runs FETCH commands while watching FlagChange on the
	// selected mailbox should therefore treat a message buffer that lacks a
	// requested item as incomplete and re-fetch it, or keep FlagChange out of
	// the SELECTED specifier of its watch.
	//
	// With imap.SearchRes(), the saved set's membership may be unknown to the
	// client. Any UID-bearing response can therefore be attributed to the
	// pending FETCH or STORE, even if the message is outside the saved set.
	Fetch func(msg *FetchMessageData)

	// Requires ENABLE QRESYNC.
	Vanished func(data *imap.VanishedData)

	// Requires ENABLE METADATA or ENABLE SERVER-METADATA.
	Metadata func(mailbox string, entries []string)

	// Called when the server sends an unsolicited LIST response.
	//
	// Used with NOTIFY MailboxName events (RFC 5465) to detect mailbox
	// creation, deletion, or renaming, and for subscription changes.
	//
	// A LIST command in flight absorbs the unsolicited LIST responses whose
	// mailbox its reference and pattern match: those reach the command's
	// result instead of this handler (the two are indistinguishable on the
	// wire). An application that needs every notification should avoid running
	// LIST while it depends on this handler, or reconcile the command's own
	// results against the changes it expected to be notified of.
	List func(data *imap.ListData)

	// Called when the server sends an unsolicited STATUS response.
	//
	// Commonly used with NOTIFY to receive mailbox status updates
	// for non-selected mailboxes (RFC 5465).
	//
	// A STATUS command in flight absorbs the unsolicited STATUS responses for
	// the mailbox it asked about: they are merged into the command's result
	// and do not reach this handler. An application that needs every
	// notification should avoid running STATUS for a watched mailbox while it
	// depends on this handler.
	Status func(data *imap.StatusData)

	// Called when the server sends NOTIFICATIONOVERFLOW (RFC 5465).
	//
	// Indicates the server has disabled all NOTIFY notifications.
	NotificationOverflow func()
}

// command is an interface for IMAP commands.
//
// Commands are represented by the Command type, but can be extended by other
// types (e.g. CapabilityCommand).
type command interface {
	base() *commandBase
}

type commandBase struct {
	tag  string
	name string
	// seq orders the commands by when they were sent.
	seq  uint64
	done chan struct{}
	err  error // immutable once done is closed; waiters only read it
}

func (cmd *commandBase) base() *commandBase {
	return cmd
}

// poll acquires the published result without consuming it. Validation errors
// created before sending a command have no completion channel.
func (cmd *commandBase) poll() (error, bool) {
	if cmd.done == nil {
		return cmd.err, true
	}
	select {
	case <-cmd.done:
		return cmd.err, true
	default:
		return nil, false
	}
}

func (cmd *commandBase) wait() error {
	if cmd.done != nil {
		<-cmd.done
	}
	return cmd.err
}

// Command is a basic IMAP command.
type Command struct {
	commandBase
}

// Wait blocks until the command has completed.
func (cmd *Command) Wait() error {
	return cmd.wait()
}

type loginCommand struct {
	Command
	// caps holds the capabilities the server sent while the command was the
	// oldest one in flight; see Client.handleCapability.
	caps imap.CapSet
}

// logoutCommand is a LOGOUT command.
type logoutCommand struct {
	Command
}
