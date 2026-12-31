package imapclient_test

import (
	"bufio"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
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

// Adapted from Saurabh's emersion/go-imap#822. A greeting without a
// capability list must not start a CAPABILITY command ahead of STARTTLS.
func TestStartTLSWaitsForGreeting(t *testing.T) {
	for _, tc := range []struct{ name, greeting string }{
		{"with capabilities", "* OK [CAPABILITY IMAP4rev1 STARTTLS] ready\r\n"},
		{"without capabilities", "* OK ready\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			defer serverConn.Close()
			defer clientConn.Close()
			if err := serverConn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}

			errCh := make(chan error, 1)
			go func() {
				client, err := imapclient.NewStartTLS(clientConn, &imapclient.Options{
					TLSConfig:       &tls.Config{ServerName: "mail.example.org"},
					ResponseTimeout: 3 * time.Second,
				})
				if err == nil {
					client.Close()
				}
				errCh <- err
			}()

			// The client must stay silent until the server has sent its greeting
			if err := serverConn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 64)
			if n, err := serverConn.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("Read() before greeting = %q, %v, want a timeout", buf[:n], err)
			}
			if err := serverConn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}

			if _, err := io.WriteString(serverConn, tc.greeting); err != nil {
				t.Fatalf("failed to write greeting: %v", err)
			}

			line, err := bufio.NewReader(serverConn).ReadString('\n')
			if err != nil {
				t.Fatalf("failed to read command: %v", err)
			} else if line != "T1 STARTTLS\r\n" {
				t.Fatalf("got command %q, want STARTTLS", line)
			}

			if _, err := io.WriteString(serverConn, "T1 NO not available\r\n"); err != nil {
				t.Fatalf("failed to write response: %v", err)
			}
			var e *imap.Error
			if err := <-errCh; !errors.As(err, &e) || e.Type != imap.StatusResponseTypeNo {
				t.Fatalf("NewStartTLS() = %v, want the tagged NO", err)
			}
		})
	}
}
