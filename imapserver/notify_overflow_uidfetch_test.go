package imapserver_test

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
	"github.com/migadu/go-imap/imapserver/imapmemserver"
)

// uidFetchOverflowSession answers UID FETCH with the message whose EXISTS is
// the pending update of overflowSession.
type uidFetchOverflowSession struct {
	*overflowSession
}

func (s *uidFetchOverflowSession) Fetch(ctx context.Context, w *imapserver.FetchWriter, numSet imap.NumSet, options *imap.FetchOptions) error {
	m := w.CreateMessage(42)
	m.WriteUID(7)
	return m.Close()
}

// WriteNotificationOverflow returns the connection to ordinary delivery before
// it writes the response, so that a command which the client sends on reading
// the response finds delivery resumed. A command that completes with a sync
// point would report the pending updates either way, as the sync point runs
// again when an overflow got ahead of the tagged OK. UID FETCH depends on the
// order: it looks for unannounced messages before it calls the backend, once,
// and without holding the response encoder. If delivery resumed only after the
// response, the client would get FETCH data for a message it has not been told
// about, and the EXISTS after it.
//
// The command is sent as soon as the response is read, while the goroutine
// that wrote it is held in the write, as in TestNotifyOverflowOrder.
func TestNotifyOverflowUIDFetchAnnouncesMessage(t *testing.T) {
	memServer := imapmemserver.New()
	memServer.AddUser(imapmemserver.NewUser("user", "pass"))
	overflow := make(chan struct{})
	sess := &uidFetchOverflowSession{&overflowSession{
		SessionNotify: memServer.NewSession().(imapserver.SessionNotify),
		overflow:      overflow,
	}}
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return sess, nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapNotify: {}},
		InsecureAuth: true,
	})
	t.Cleanup(func() { srv.Close() })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := make(chan *stallOverflowConn, 1)
	go srv.Serve(stallOverflowListener{ln, false, conns})

	c := dialNotifyTest(t, ln.Addr().String())
	t.Cleanup(c.close)
	var conn *stallOverflowConn
	select {
	case conn = <-conns:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection was not accepted")
	}
	c.login(t)
	for _, cmd := range []string{"CREATE INBOX", "SELECT INBOX", "NOTIFY NONE"} {
		if resp := c.cmd("%s", cmd); !strings.Contains(resp, " OK ") {
			t.Fatalf("%s: %q", cmd, resp)
		}
	}
	sess.pending.Store(true)
	if resp := c.cmd("NOOP"); strings.Contains(resp, "EXISTS") {
		t.Fatalf("NOTIFY NONE did not suppress the update: %q", resp)
	}

	close(overflow)
	got, err := c.readLine(5 * time.Second)
	if err != nil || !strings.Contains(got, "[NOTIFICATIONOVERFLOW]") {
		t.Fatalf("got %q (%v), want the overflow response", got, err)
	}
	got += c.cmd("UID FETCH 7 (UID)")

	// Otherwise the command didn't run while the response was held back.
	select {
	case <-conn.received:
	default:
		t.Fatal("the overflow response was not held back")
	}
	if conn.timedOut.Load() {
		t.Fatal("the command arrived too late")
	}

	exists, fetch := strings.Index(got, "* 42 EXISTS"), strings.Index(got, "* 42 FETCH (")
	if exists < 0 || fetch < exists {
		t.Fatalf("got %q, want EXISTS for the new message before its FETCH data", got)
	}
}
