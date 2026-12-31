package imapclient_test

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapclient"
)

// Saurabh's emersion/go-imap#822 (0171bdd) calls out BYE greetings.
// A refusal with a server response code must remain visible to callers.
func TestNewStartTLSReturnsGreetingBye(t *testing.T) {
	conn, peer := net.Pipe()
	defer peer.Close()
	defer conn.Close()
	if err := peer.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		client, err := imapclient.NewStartTLS(conn, &imapclient.Options{
			TLSConfig:       &tls.Config{ServerName: "mail.example.org"},
			ResponseTimeout: 3 * time.Second,
		})
		if client != nil {
			client.Close()
		}
		done <- err
	}()
	if _, err := io.WriteString(peer, "* BYE [UNAVAILABLE] server maintenance\r\n"); err != nil {
		t.Fatal(err)
	}
	peer.Close()
	select {
	case err := <-done:
		var e *imap.Error
		if !errors.As(err, &e) || e.Type != imap.StatusResponseTypeBye || e.Code != imap.ResponseCodeUnavailable || e.Text != "server maintenance" {
			t.Fatalf("NewStartTLS returned %T %v, want *imap.Error with BYE [UNAVAILABLE] server maintenance", err, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("NewStartTLS did not return after the BYE greeting")
	}
}

// Both the greeting and reader shutdown are ready when WaitGreeting starts.
// Repeated calls should always report the refusal, even after the reader exits.
func TestWaitGreetingAfterBye(t *testing.T) {
	conn, peer := net.Pipe()
	defer peer.Close()
	client := imapclient.New(conn, &imapclient.Options{ResponseTimeout: 3 * time.Second})
	defer client.Close()
	if _, err := io.WriteString(peer, "* BYE maintenance\r\n"); err != nil {
		t.Fatal(err)
	}
	peer.Close()
	select {
	case <-client.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("reader did not exit after BYE")
	}
	for range 32 {
		err := client.WaitGreeting()
		var e *imap.Error
		if !errors.As(err, &e) || e.Type != imap.StatusResponseTypeBye || e.Text != "maintenance" {
			t.Fatalf("WaitGreeting returned %v, want BYE maintenance", err)
		}
	}
}
