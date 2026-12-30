package imapserver_test

import (
	"strings"
	"testing"

	"github.com/migadu/go-imap"
)

// Adapted from Nicolas Sitbon's TestExpectMailboxInvalidUTF8
// (emersion/go-imap#791). Exercise mailbox arguments and LIST patterns
// through the same negotiated mode, including a literal mailbox name.
func TestMailboxInvalidUTF8(t *testing.T) {
	for _, mode := range []imap.Cap{imap.CapUTF8Accept, imap.CapIMAP4rev2} {
		t.Run(string(mode), func(t *testing.T) {
			rc := newSearchRev2Conn(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapIMAP4rev2: {}})
			if resp := rc.do("ENABLE " + string(mode)); !strings.Contains(resp, "* ENABLED "+string(mode)) {
				t.Fatalf("ENABLE response = %q", resp)
			}
			invalid := []string{"\"bad\xffname\"", "{3+}\r\na\xffb", "\"a\u0085b\""}
			if mode == imap.CapUTF8Accept {
				// RFC 6855 section 3 explicitly excludes these characters.
				invalid = append(invalid, "\"a\x7fb\"", "{3+}\r\na\x01b", "\"a\u2028b\"", "\"a\u2029b\"")
			}
			for _, name := range invalid {
				for _, prefix := range []string{"CREATE ", "LIST \"\" ", "LSUB \"\" "} {
					if _, tagged := rc.try(prefix + name); !strings.Contains(tagged, " BAD ") {
						t.Errorf("%q got %q, want BAD", prefix+name, tagged)
					}
				}
			}
			if mode == imap.CapIMAP4rev2 {
				// RFC 5198 §2 discourages ASCII controls but allows them.
				rc.do("CREATE {3+}\r\na\tb")
			}
			rc.do(`CREATE "R&D/Größe"`)
			rc.do(`SELECT "R&D/Größe"`)
		})
	}
}
