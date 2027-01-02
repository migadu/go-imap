package imapserver_test

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
	"github.com/migadu/go-imap/imapserver/imapmemserver"
)

// bulkStoreMessages is the number of messages one STORE changes in this test.
// It is more than the 1024 queued updates after which the in-memory backend
// declares a notification overflow.
const bulkStoreMessages = 1100

// newBulkStoreTest starts the in-memory server with an INBOX of
// bulkStoreMessages messages. hook is called with everything the server is
// about to write, on any connection.
func newBulkStoreTest(t *testing.T, hook func(b []byte)) (addr string) {
	t.Helper()

	user := imapmemserver.NewUser("user", "pass")
	if err := user.Create(context.Background(), "INBOX", nil); err != nil {
		t.Fatalf("Create: %v", err)
	}
	for i := 0; i < bulkStoreMessages; i++ {
		if _, err := user.Append(context.Background(), "INBOX", strings.NewReader("hello"), &imap.AppendOptions{}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	memServer := imapmemserver.New()
	memServer.AddUser(user)

	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return memServer.NewSession(), nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapNotify: {}},
		InsecureAuth: true,
	})
	t.Cleanup(func() { srv.Close() })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	go srv.Serve(&writeHookListener{ln, hook})
	return ln.Addr().String()
}

// bulkStoreDial returns a logged-in connection, with INBOX selected if asked.
func bulkStoreDial(t *testing.T, addr string, selectInbox bool) *notifyTestConn {
	t.Helper()
	c := dialNotifyTest(t, addr)
	t.Cleanup(c.close)
	c.login(t)
	if selectInbox {
		if resp := c.cmd("SELECT INBOX"); !strings.Contains(resp, " OK ") {
			t.Fatalf("SELECT failed: %q", resp)
		}
	}
	return c
}

// A STORE queues the flag update of every message it changes and raises its
// single flag event afterwards. A watch for new and expunged messages of the
// selected mailbox leaves flag changes out, so none of these updates is ever
// sent to the client (RFC 5465 section 3.1). They must not count as a backlog
// either, whichever event the server is handling while they are queued.
//
// Here the server is writing the notification for another event when a STORE
// over more than 1024 messages completes on a second connection. The write is
// held until then, so the server next looks at the queue with all the flag
// updates in it, and before it has seen the flag event.
func TestNotifyUnrequestedBulkStoreBehindOtherEvent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		notify string
		event  string // command of a third connection which raises the other event
		stall  string // part of the notification for it
		first  uint32 // number of the first message added after the STORE
	}{
		{
			name:   "MailboxCreated",
			notify: "NOTIFY SET (SELECTED (MessageNew MessageExpunge)) (PERSONAL (MailboxName))",
			event:  "CREATE Other",
			stall:  "* LIST ",
			first:  bulkStoreMessages + 1,
		},
		{
			name:   "NewMessage",
			notify: "NOTIFY SET (SELECTED (MessageNew MessageExpunge))",
			event:  "APPEND INBOX {5}\r\nhello",
			stall:  fmt.Sprintf("* %d EXISTS\r\n", bulkStoreMessages+1),
			first:  bulkStoreMessages + 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				armed    atomic.Bool
				timedOut atomic.Bool
				stalled  = make(chan struct{})
				release  = make(chan struct{})
			)
			addr := newBulkStoreTest(t, func(b []byte) {
				if !bytes.Contains(b, []byte(tc.stall)) || !armed.CompareAndSwap(true, false) {
					return
				}
				close(stalled)
				select {
				case <-release:
				case <-time.After(10 * time.Second):
					timedOut.Store(true)
				}
			})

			watcher := bulkStoreDial(t, addr, true)
			if resp := watcher.cmd("%s", tc.notify); !strings.Contains(resp, " OK ") {
				t.Fatalf("%s failed: %q", tc.notify, resp)
			}
			storer := bulkStoreDial(t, addr, true)
			// The third connection has no mailbox selected, so the watcher is
			// the only one to be sent anything for the event.
			third := bulkStoreDial(t, addr, false)

			armed.Store(true)
			if resp := third.cmd("%s", tc.event); !strings.Contains(resp, " OK ") {
				t.Fatalf("%s failed: %q", tc.event, resp)
			}
			select {
			case <-stalled:
			case <-time.After(10 * time.Second):
				t.Fatalf("the notification for %s was never written", tc.event)
			}
			if resp := storer.cmd(`STORE 1:%d +FLAGS.SILENT (\Seen)`, bulkStoreMessages); !strings.Contains(resp, " OK ") {
				t.Fatalf("STORE failed: %q", resp)
			}
			close(release)

			line, err := watcher.readLine(10 * time.Second)
			if err != nil || !strings.Contains(line, tc.stall) {
				t.Fatalf("got %q (%v), want the notification for %s", line, err, tc.event)
			}
			if timedOut.Load() {
				t.Fatal("the STORE did not complete while the notification was held")
			}

			// The watch is still in place: a new message is notified, and it is
			// the next thing the client is told.
			storer.appendMessage(t, "INBOX")
			want := fmt.Sprintf("* %d EXISTS\r\n", tc.first)
			line, err = watcher.readLine(10 * time.Second)
			switch {
			case err != nil:
				t.Fatalf("waiting for the new message to be notified: %v", err)
			case strings.Contains(line, "NOTIFICATIONOVERFLOW"):
				t.Fatalf("flag changes the client did not ask for ended the watch: %q", line)
			case line != want:
				t.Fatalf("got %q, want %q", line, want)
			}

			// The flag changes were dropped, not kept for the next command.
			if resp := watcher.cmd("NOOP"); strings.Count(resp, "\r\n") != 1 {
				t.Errorf("NOOP reported %d lines, want only its completion", strings.Count(resp, "\r\n"))
			}
		})
	}
}
