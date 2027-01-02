package imapserver

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/migadu/go-imap"
)

// discardTestSession is a session of a mailbox with the writers that deliver
// its updates and what they wrote.
type discardTestSession struct {
	*SessionTracker
	w    *UpdateWriter
	hold *UpdateWriter // forbids FETCH responses, as before UID FETCH
	out  *bytes.Buffer
}

// newDiscardTestSession returns a new session of the mailbox. With filtered
// set, its connection has a NOTIFY watch that reports new and expunged
// messages of the selected mailbox and no flag changes.
func newDiscardTestSession(t *testing.T, mbox *MailboxTracker, filtered bool) *discardTestSession {
	t.Helper()
	local, peer := net.Pipe()
	t.Cleanup(func() { local.Close(); peer.Close() })
	out := new(bytes.Buffer)
	conn := &Conn{
		conn:   local,
		bw:     bufio.NewWriter(out),
		state:  imap.ConnStateSelected,
		server: New(&Options{Caps: imap.CapSet{imap.CapIMAP4rev1: {}}}),
	}
	if filtered {
		conn.setNotifySelectedEvents(&imap.NotifyOptions{Items: []imap.NotifyItem{{
			MailboxSpec: imap.NotifyMailboxSpecSelected,
			Events:      []imap.NotifyEvent{imap.NotifyEventMessageNew, imap.NotifyEventMessageExpunge},
		}}}, nil)
	}
	st := mbox.NewSession()
	t.Cleanup(st.Close)
	return &discardTestSession{
		SessionTracker: st,
		w:              &UpdateWriter{conn: conn, allowExpunge: true},
		hold:           &UpdateWriter{conn: conn, allowExpunge: true, holdFetch: true},
		out:            out,
	}
}

// discardTest has three sessions of one mailbox, which are queued the same
// updates. plain has no watch and shows everything there is. filtered and
// discarding have the watch. Only discarding calls DiscardMessageFlags, and
// the client must not be able to tell the two apart.
type discardTest struct {
	t                           *testing.T
	mbox                        *MailboxTracker
	plain, filtered, discarding *discardTestSession
}

func newDiscardTest(t *testing.T, numMessages uint32) *discardTest {
	mbox := NewMailboxTracker(numMessages)
	return &discardTest{
		t:          t,
		mbox:       mbox,
		plain:      newDiscardTestSession(t, mbox, false),
		filtered:   newDiscardTestSession(t, mbox, true),
		discarding: newDiscardTestSession(t, mbox, true),
	}
}

func (dt *discardTest) flags(seqNum uint32, uid imap.UID) {
	dt.t.Helper()
	if err := dt.mbox.QueueMessageFlags(seqNum, uid, []imap.Flag{imap.FlagSeen}, 0, nil); err != nil {
		dt.t.Fatal(err)
	}
}

func (dt *discardTest) expunge(seqNum uint32, uid imap.UID) {
	dt.t.Helper()
	if err := dt.mbox.QueueExpunge(seqNum, uid); err != nil {
		dt.t.Fatal(err)
	}
}

func (dt *discardTest) exists(n uint32) {
	dt.t.Helper()
	if err := dt.mbox.QueueNumMessages(n); err != nil {
		dt.t.Fatal(err)
	}
}

// poll delivers to all three sessions.
func (dt *discardTest) poll(allowExpunge, holdFetch bool) {
	dt.t.Helper()
	for _, sess := range []*discardTestSession{dt.plain, dt.filtered, dt.discarding} {
		w := sess.w
		if holdFetch {
			w = sess.hold
		}
		if err := sess.Poll(w, allowExpunge); err != nil {
			dt.t.Fatal(err)
		}
	}
}

// discard removes the flag updates of the discarding session, which must leave
// the given number of updates, and checks that the session still translates
// every sequence number as the one which kept them does.
func (dt *discardTest) discard(want int) {
	dt.t.Helper()
	if got := dt.discarding.DiscardMessageFlags(); got != want {
		dt.t.Fatalf("DiscardMessageFlags() = %v, want %v updates left", got, want)
	}
	if got := dt.discarding.QueuedUpdates(); got != want {
		dt.t.Fatalf("QueuedUpdates() = %v after DiscardMessageFlags, want %v", got, want)
	}
	for seqNum := uint32(0); seqNum <= 12; seqNum++ {
		if got, want := dt.discarding.DecodeSeqNum(seqNum), dt.filtered.DecodeSeqNum(seqNum); got != want {
			dt.t.Errorf("DecodeSeqNum(%v) = %v after DiscardMessageFlags, want %v", seqNum, got, want)
		}
		if got, want := dt.discarding.EncodeSeqNum(seqNum), dt.filtered.EncodeSeqNum(seqNum); got != want {
			dt.t.Errorf("EncodeSeqNum(%v) = %v after DiscardMessageFlags, want %v", seqNum, got, want)
		}
	}
	if got, want := dt.discarding.EncodeNumMessages(), dt.filtered.EncodeNumMessages(); got != want {
		dt.t.Errorf("EncodeNumMessages() = %v after DiscardMessageFlags, want %v", got, want)
	}
}

// check compares what the three sessions were sent. want is what the sessions
// with the watch get, and fetches the number of FETCH responses the one without
// it gets on top.
func (dt *discardTest) check(want string, fetches int) {
	dt.t.Helper()
	if got := dt.filtered.out.String(); got != want {
		dt.t.Errorf("the session which kept its flag updates was sent %q, want %q", got, want)
	}
	if got := dt.discarding.out.String(); got != want {
		dt.t.Errorf("the session which discarded its flag updates was sent %q, want %q", got, want)
	}
	var rest strings.Builder
	n := 0
	for _, line := range strings.SplitAfter(dt.plain.out.String(), "\r\n") {
		if strings.Contains(line, " FETCH ") {
			n++
			continue
		}
		rest.WriteString(line)
	}
	if rest.String() != want || n != fetches {
		dt.t.Errorf("the session without a watch was sent %q, want %q and %v FETCH responses", dt.plain.out.String(), want, fetches)
	}
}

// Flag updates are taken out from between the others, which are delivered in
// the same order and with the same sequence numbers as if they had stayed.
func TestSessionTrackerDiscardMessageFlags(t *testing.T) {
	dt := newDiscardTest(t, 5)
	dt.flags(2, 20)
	dt.expunge(3, 30) // 4 messages
	dt.flags(3, 40)
	dt.exists(6)
	if err := dt.mbox.QueueMailboxFlags([]imap.Flag{imap.FlagSeen}); err != nil {
		t.Fatal(err)
	}
	dt.flags(6, 60)
	dt.expunge(1, 10) // 5 messages
	dt.flags(1, 20)

	if got := dt.discarding.QueuedUpdates(); got != 8 {
		t.Fatalf("QueuedUpdates() = %v, want 8", got)
	}
	dt.discard(4)
	// Nothing is left to remove.
	dt.discard(4)
	if got := dt.filtered.QueuedUpdates(); got != 8 {
		t.Fatalf("another session has %v updates queued, want 8: it discarded nothing", got)
	}

	dt.poll(true, false)
	dt.check("* 3 EXPUNGE\r\n* 6 EXISTS\r\n* FLAGS (\\Seen)\r\n* 1 EXPUNGE\r\n", 4)
	dt.discard(0)
}

// An expunge which may not be delivered yet stays at the head of the queue.
// The flag updates behind it go, and the updates behind it which remain are
// delivered once it may be.
func TestSessionTrackerDiscardMessageFlagsBehindExpunge(t *testing.T) {
	dt := newDiscardTest(t, 5)
	dt.flags(1, 10)
	dt.exists(6)
	dt.flags(6, 60)
	dt.expunge(2, 20) // 5 messages
	dt.flags(2, 30)
	dt.exists(7)
	dt.flags(7, 70)

	dt.poll(false, false)
	dt.check("* 6 EXISTS\r\n", 2)
	dt.discard(2)

	// Still not allowed: nothing moves, and new flag updates go as well.
	dt.flags(5, 60)
	dt.poll(false, false)
	dt.check("* 6 EXISTS\r\n", 2)
	dt.discard(2)

	dt.exists(8)
	dt.flags(8, 80)
	dt.poll(true, false)
	dt.check("* 6 EXISTS\r\n* 2 EXPUNGE\r\n* 7 EXISTS\r\n* 8 EXISTS\r\n", 6)
	dt.discard(0)
}

// A Poll which must not write FETCH responses announces the new messages and
// puts the flag updates it skipped back in the queue, renumbered for the
// expunges it delivered. Those go too, in this session only.
func TestSessionTrackerDiscardMessageFlagsKeptBack(t *testing.T) {
	dt := newDiscardTest(t, 5)
	dt.flags(2, 20)
	dt.flags(1, 10)
	dt.expunge(1, 10) // 4 messages
	dt.exists(6)
	dt.flags(6, 60)
	dt.expunge(3, 40) // 5 messages
	dt.flags(4, 50)

	dt.poll(true, true)
	dt.check("* 1 EXPUNGE\r\n* 6 EXISTS\r\n", 0)
	// Kept back: the flags of the message which is number 1 now, then the three
	// updates after the new messages.
	if got := dt.filtered.QueuedUpdates(); got != 4 {
		t.Fatalf("QueuedUpdates() = %v after a Poll without FETCH responses, want 4", got)
	}
	dt.discard(1)

	dt.poll(true, false)
	dt.check("* 1 EXPUNGE\r\n* 6 EXISTS\r\n* 3 EXPUNGE\r\n", 3)
	if plain := dt.plain.out.String(); !strings.Contains(plain, "* 6 EXISTS\r\n* 1 FETCH (UID 20 ") {
		t.Errorf("the session without a watch was sent %q, want the flags kept back for UID 20 under its new number", plain)
	}
	dt.discard(0)
}

// With QRESYNC, expunges are reported by UID, and expunges which follow each
// other in the queue share one VANISHED response. A flag update between two
// expunges keeps them apart, also when nothing is written for it. Taking it out
// therefore changes how the expunges around it are reported: the same UIDs, in
// fewer responses.
func TestSessionTrackerDiscardMessageFlagsMergesVanished(t *testing.T) {
	dt := newDiscardTest(t, 5)
	for _, sess := range []*discardTestSession{dt.plain, dt.filtered, dt.discarding} {
		sess.w.conn.enabled = imap.CapSet{imap.CapQResync: {}}
	}
	dt.expunge(1, 1) // 4 messages
	dt.flags(1, 2)
	dt.expunge(1, 2) // 3 messages
	dt.flags(2, 4)
	dt.expunge(3, 5) // 2 messages
	dt.discard(3)

	dt.poll(true, false)
	if got, want := dt.filtered.out.String(), "* VANISHED 1\r\n* VANISHED 2\r\n* VANISHED 5\r\n"; got != want {
		t.Errorf("the session which kept its flag updates was sent %q, want %q", got, want)
	}
	if got, want := dt.discarding.out.String(), "* VANISHED 1:2,5\r\n"; got != want {
		t.Errorf("the session which discarded its flag updates was sent %q, want %q", got, want)
	}
	// The session without a watch shows what kept the expunges apart.
	lines := strings.SplitAfter(dt.plain.out.String(), "\r\n")
	if len(lines) != 6 || lines[0] != "* VANISHED 1\r\n" || !strings.HasPrefix(lines[1], "* 1 FETCH (UID 2 ") ||
		lines[2] != "* VANISHED 2\r\n" || !strings.HasPrefix(lines[3], "* 2 FETCH (UID 4 ") || lines[4] != "* VANISHED 5\r\n" {
		t.Errorf("the session without a watch was sent %q, want each expunge in a VANISHED response of its own with the flags in between", dt.plain.out.String())
	}
	dt.discard(0)
}

// The queue does not hold on to the memory of what was removed.
func TestSessionTrackerDiscardMessageFlagsFreesQueue(t *testing.T) {
	mbox := NewMailboxTracker(3)
	sess := mbox.NewSession()
	defer sess.Close()

	if got := sess.DiscardMessageFlags(); got != 0 {
		t.Fatalf("DiscardMessageFlags() = %v on an empty queue, want 0", got)
	}
	for i := 0; i < 2000; i++ {
		if err := mbox.QueueMessageFlags(1, 10, []imap.Flag{imap.FlagSeen}, 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := sess.DiscardMessageFlags(); got != 0 || sess.queue != nil {
		t.Fatalf("DiscardMessageFlags() = %v with capacity for %v updates left, want an empty queue", got, cap(sess.queue))
	}

	if err := mbox.QueueExpunge(3, 30); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2000; i++ {
		if err := mbox.QueueMessageFlags(1, 10, []imap.Flag{imap.FlagSeen}, 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := mbox.QueueNumMessages(3); err != nil {
		t.Fatal(err)
	}
	if got := sess.DiscardMessageFlags(); got != 2 || cap(sess.queue) != 2 {
		t.Fatalf("DiscardMessageFlags() = %v with capacity for %v updates left, want 2 and 2", got, cap(sess.queue))
	}
	// With no flag update in it the queue is left as it is.
	queue := sess.queue
	if got := sess.DiscardMessageFlags(); got != 2 || &sess.queue[0] != &queue[0] {
		t.Fatalf("DiscardMessageFlags() = %v without flag updates, want 2 and the same queue", got)
	}
	if got := sess.EncodeNumMessages(); got != 3 {
		t.Fatalf("EncodeNumMessages() = %v, want 3", got)
	}
}

// DiscardMessageFlags runs next to Poll, Idle and new updates. Whatever the
// interleaving, the client is sent every new message and every expunge once and
// in order, and a flag change only for a message it knows under that number.
func TestSessionTrackerDiscardMessageFlagsConcurrent(t *testing.T) {
	const rounds = 2000

	mbox := NewMailboxTracker(0)
	sess := newDiscardTestSession(t, mbox, false)

	var wg sync.WaitGroup
	done := make(chan struct{})
	errs := make(chan error, 3)
	wg.Add(3)
	go func() {
		defer wg.Done()
		if err := sess.Idle(sess.w, done); err != nil {
			errs <- fmt.Errorf("Idle: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
			}
			w := sess.w
			if i%3 == 2 {
				w = sess.hold
			}
			if err := sess.Poll(w, i%2 == 0); err != nil {
				errs <- fmt.Errorf("Poll: %v", err)
				return
			}
			runtime.Gosched()
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			sess.DiscardMessageFlags()
			runtime.Gosched()
		}
	}()

	var want strings.Builder
	n := uint32(0)
	for i := 0; i < rounds; i++ {
		n++
		if err := mbox.QueueNumMessages(n); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&want, "* %v EXISTS\r\n", n)
		for j := 0; j < 3; j++ {
			if err := mbox.QueueMessageFlags(n, imap.UID(i+1), []imap.Flag{imap.FlagSeen}, 0, nil); err != nil {
				t.Fatal(err)
			}
		}
		if i%7 == 6 {
			if err := mbox.QueueExpunge(1, 0); err != nil {
				t.Fatal(err)
			}
			n--
			want.WriteString("* 1 EXPUNGE\r\n")
		}
		// Let the other goroutines in, also on a single processor. They yield
		// in turn, so nobody waits to be preempted.
		runtime.Gosched()
	}
	close(done)
	wg.Wait()
	select {
	case err := <-errs:
		t.Fatal(err)
	default:
	}
	if err := sess.Poll(sess.w, true); err != nil {
		t.Fatal(err)
	}
	if got := sess.DiscardMessageFlags(); got != 0 {
		t.Fatalf("DiscardMessageFlags() = %v after a full Poll, want 0", got)
	}

	var got strings.Builder
	known := uint32(0) // messages the client has been told about
	for _, line := range strings.SplitAfter(sess.out.String(), "\r\n") {
		var num uint32
		var kind string
		if _, err := fmt.Sscanf(line, "* %d %s", &num, &kind); err != nil {
			if line != "" {
				t.Fatalf("unexpected response %q", line)
			}
			continue
		}
		switch kind {
		case "EXISTS":
			known = num
		case "EXPUNGE":
			known--
		case "FETCH":
			if num == 0 || num > known {
				t.Fatalf("got %q while the client knows %v messages", line, known)
			}
			continue
		default:
			t.Fatalf("unexpected response %q", line)
		}
		got.WriteString(line)
	}
	if got.String() != want.String() {
		t.Errorf("the new messages and expunges sent to the client differ from the ones queued: got %v lines, want %v", strings.Count(got.String(), "\r\n"), strings.Count(want.String(), "\r\n"))
	}
}
