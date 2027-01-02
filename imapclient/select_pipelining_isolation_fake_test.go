package imapclient_test

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapclient"
	"github.com/migadu/go-imap/imapserver"
	"github.com/migadu/go-imap/imapserver/imapmemserver"
)

// The tests in this file check closeSelectBoundarySession itself. The tests
// built on that session wait for its flag update, and what they exercise
// depends on the update reaching the client while INBOX is still selected.

// The flag update must not be written before the test fires the trigger. The
// tests built on the session fire it once they have sent the commands of
// their scenario, and an update written earlier would reach the client before
// those commands are pending.
//
// A flag update which is pending when the server stops NotifyPoll must be
// written by the call the server starts next. The server stops and restarts
// NotifyPoll around every change of the selected mailbox, so a pipelined
// CLOSE or SELECT can end a call before the test fires the trigger.
//
// The update must also be written only once. The calls started after the
// write find the trigger fired too, and a second FETCH from one of them would
// reach the client after CLOSE, or with another mailbox selected.
func TestCloseSelectBoundarySessionWritesAfterNotifyPollRestart(t *testing.T) {
	mem := imapmemserver.New()
	user := imapmemserver.NewUser(testUsername, testPassword)
	if err := user.Create(context.Background(), "INBOX", nil); err != nil {
		t.Fatal(err)
	}
	mem.AddUser(user)

	sess := &closeSelectBoundarySession{
		Session: mem.NewSession(),
		trigger: make(chan struct{}),
		written: make(chan struct{}),
		settled: make(chan struct{}),
	}
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return sess, nil, nil
		},
		Caps: imap.CapSet{
			imap.CapIMAP4rev1: {},
			imap.CapNotify:    {},
		},
		InsecureAuth: true,
	})
	t.Cleanup(func() { srv.Close() })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go srv.Serve(ln)

	fetchCh := make(chan imap.UID, 4)
	c, err := imapclient.DialInsecure(ln.Addr().String(), &imapclient.Options{
		UnilateralDataHandler: &imapclient.UnilateralDataHandler{
			Fetch: func(msg *imapclient.FetchMessageData) {
				if buf, err := msg.Collect(); err == nil {
					fetchCh <- buf.UID
				}
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })

	if err := c.Login(testUsername, testPassword).Wait(); err != nil {
		t.Fatal(err)
	}
	app := c.Append("INBOX", 4, nil)
	_, _ = app.Write([]byte("test"))
	_ = app.Close()
	if _, err := app.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	notifyCmd, err := c.Notify(&imap.NotifyOptions{
		Items: []imap.NotifyItem{{
			MailboxSpec: imap.NotifyMailboxSpecSelected,
			Events: []imap.NotifyEvent{
				imap.NotifyEventMessageNew,
				imap.NotifyEventMessageExpunge,
				imap.NotifyEventFlagChange,
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := notifyCmd.Wait(); err != nil {
		t.Fatal(err)
	}

	// SELECT stops the NotifyPoll call started by NOTIFY, which has nothing
	// to write as long as the trigger has not fired, and starts another one
	// with INBOX selected again.
	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}

	// The server has waited for the stopped call to return, so a write made
	// without the trigger is counted by now.
	if n := sess.writes.Load(); n != 0 {
		t.Fatalf("the flag update was written %d time(s) before the trigger fired", n)
	}
	close(sess.trigger)
	if !sess.waitWritten() {
		t.Fatal("the flag update was not written after NotifyPoll was stopped before the trigger and started again")
	}
	select {
	case uid := <-fetchCh:
		if uid != 1 {
			t.Errorf("UnilateralDataHandler.Fetch UID = %d, want 1", uid)
		}
	case <-time.After(closeSelectBoundaryTimeout):
		t.Error("the flag update did not reach the client")
	}

	// Another SELECT stops the call which wrote the update and starts one
	// more. Only the new call can still signal settled, and it does so once
	// it has found the trigger fired and had its chance to write.
	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sess.settled:
	case <-c.Closed():
		t.Fatalf("the connection was closed after NotifyPoll was started again; the flag update was written %d time(s), want 1", sess.writes.Load())
	case <-time.After(closeSelectBoundaryTimeout):
		t.Fatalf("NotifyPoll, started again after the write, did not get past the trigger; the flag update was written %d time(s), want 1", sess.writes.Load())
	}
	if err := c.Noop().Wait(); err != nil {
		t.Fatalf("NOOP after NotifyPoll was started again: %v", err)
	}
	if n := sess.writes.Load(); n != 1 {
		t.Errorf("the flag update was written %d time(s), want 1", n)
	}
	// The Fetch handler runs on its own goroutine, so a second FETCH could be
	// missed here. The write count above can't miss it.
	select {
	case uid := <-fetchCh:
		t.Errorf("a second FETCH reached UnilateralDataHandler.Fetch (UID %d)", uid)
	default:
	}
}

// statusStubSession answers STATUS right away and counts the calls.
type statusStubSession struct {
	imapserver.Session
	calls atomic.Int32
}

func (s *statusStubSession) Status(ctx context.Context, mailbox string, options *imap.StatusOptions) (*imap.StatusData, error) {
	s.calls.Add(1)
	return &imap.StatusData{Mailbox: mailbox}, nil
}

// STATUS must not complete before the flag update is written. The server
// would go on to the pipelined CLOSE or SELECT, and the update would no
// longer be written while INBOX is selected.
func TestCloseSelectBoundarySessionHoldsStatusUntilWritten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &statusStubSession{}
		sess := &closeSelectBoundarySession{
			Session: backend,
			trigger: make(chan struct{}),
			written: make(chan struct{}),
		}
		// The deferred cancel releases a call which is still held when the
		// test fails.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan error, 1)
		go func() {
			_, err := sess.Status(ctx, "Archive", &imap.StatusOptions{NumMessages: true})
			done <- err
		}()

		// Wait until the call has returned or can only be woken by the test.
		synctest.Wait()
		if n := backend.calls.Load(); n != 0 {
			t.Fatalf("STATUS reached the backend %d time(s) before the flag update was written", n)
		}
		select {
		case err := <-done:
			t.Fatalf("Status returned before the flag update was written (err = %v)", err)
		default:
		}

		close(sess.written)
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
		default:
			t.Fatal("Status did not return once the flag update was written")
		}
		if n := backend.calls.Load(); n != 1 {
			t.Errorf("STATUS reached the backend %d time(s), want 1", n)
		}
	})
}

// The sessions which gate STATUS hold the command until the test releases
// it. A test which fails first never does. The command must then end with the
// context of its connection, which the server cancels when the test shuts it
// down, and not leave the goroutine serving the connection blocked in STATUS.
func TestGatedStatusSessionsEndStatusWithContext(t *testing.T) {
	type statusSession interface {
		Status(ctx context.Context, mailbox string, options *imap.StatusOptions) (*imap.StatusData, error)
	}
	for _, tc := range []struct {
		name string
		new  func(base *closeSelectBoundarySession, inStatus, releaseStatus chan struct{}) statusSession
	}{
		{
			name: "gatedStatusBoundarySession",
			new: func(base *closeSelectBoundarySession, inStatus, releaseStatus chan struct{}) statusSession {
				return &gatedStatusBoundarySession{
					closeSelectBoundarySession: base,
					inStatus:                   inStatus,
					releaseStatus:              releaseStatus,
				}
			},
		},
		{
			name: "gatedStatusSelectSession",
			new: func(base *closeSelectBoundarySession, inStatus, releaseStatus chan struct{}) statusSession {
				return &gatedStatusSelectSession{
					closeSelectBoundarySession: base,
					inStatus:                   inStatus,
					releaseStatus:              releaseStatus,
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				backend := &statusStubSession{}
				base := &closeSelectBoundarySession{
					Session: backend,
					trigger: make(chan struct{}),
					written: make(chan struct{}),
				}
				inStatus := make(chan struct{})
				releaseStatus := make(chan struct{})
				sess := tc.new(base, inStatus, releaseStatus)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				// The test never releases STATUS itself. The deferred close
				// lets a call go which is still held when the test fails.
				defer close(releaseStatus)

				done := make(chan error, 1)
				go func() {
					_, err := sess.Status(ctx, "Archive", &imap.StatusOptions{NumMessages: true})
					done <- err
				}()

				// Wait until the call has returned or can only be woken by
				// the test.
				synctest.Wait()
				select {
				case <-inStatus:
				default:
					t.Fatal("Status did not signal that the command reached the session")
				}
				select {
				case err := <-done:
					t.Fatalf("Status returned before it was released (err = %v)", err)
				default:
				}

				cancel()
				synctest.Wait()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("Status returned %v once its context ended, want %v", err, context.Canceled)
					}
				default:
					t.Fatal("Status did not return once its context ended")
				}
				if n := backend.calls.Load(); n != 0 {
					t.Errorf("STATUS reached the backend %d time(s), want 0", n)
				}
			})
		})
	}
}
