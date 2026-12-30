package imapserver_test

import (
	"strings"
	"testing"
)

// RFC 1730 §7.3.4 and §9 put PEEK only in the FETCH request. The
// response item for RFC822.PEEK is RFC822, even on a writable SELECT.
func TestRFC822PeekResponseName(t *testing.T) {
	addr, _, closeServer := newNotifyTestServer(t)
	defer closeServer()
	c := dialNotifyTest(t, addr)
	defer c.close()
	c.login(t)
	c.cmd("CREATE INBOX")
	const msg = "Subject: test\r\n\r\nhello"
	if resp := c.cmd("APPEND INBOX {%d}\r\n%s", len(msg), msg); !strings.Contains(resp, " OK ") {
		t.Fatal(resp)
	}
	for _, selection := range []string{"SELECT", "EXAMINE"} {
		if resp := c.cmd("%s INBOX", selection); !strings.Contains(resp, " OK ") {
			t.Fatal(resp)
		}
		resp := c.cmd("UID FETCH 1 (UID FLAGS RFC822.PEEK)")
		if !strings.Contains(resp, "RFC822 {22}\r\n"+msg) || strings.Contains(resp, "RFC822.PEEK") {
			t.Errorf("%s: expected RFC822 item, got %q", selection, resp)
		}
		if flags := c.cmd("UID FETCH 1 FLAGS"); !strings.Contains(flags, "FLAGS ()") {
			t.Fatalf("%s: unexpected flags %q", selection, flags)
		}
	}
}
