package imapwire_test

import (
	"bufio"
	"errors"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/internal/imapwire"
)

func newTestDecoder(s string) *imapwire.Decoder {
	return imapwire.NewDecoder(bufio.NewReader(strings.NewReader(s)), imapwire.ConnSideServer)
}

func expectDecoderExpectError(t *testing.T, dec *imapwire.Decoder) {
	t.Helper()
	err := dec.Err()
	if err == nil {
		t.Fatal("decoder has no error")
	}
	var decErr *imapwire.DecoderExpectError
	if !errors.As(err, &decErr) {
		t.Fatalf("decoder error is %T (%v), want *DecoderExpectError", err, err)
	}
}

func TestExpectNumSetInvalid(t *testing.T) {
	dec := newTestDecoder("abc\r\n")

	var numSet imap.NumSet
	if dec.ExpectNumSet(imapwire.NumKindSeq, &numSet) {
		t.Fatal("ExpectNumSet accepted an invalid sequence-set")
	}
	expectDecoderExpectError(t, dec)
}

func TestExpectMailboxInvalidUTF7(t *testing.T) {
	dec := newTestDecoder("&\r\n")

	var name string
	if dec.ExpectMailbox(&name) {
		t.Fatal("ExpectMailbox accepted a name that is not modified UTF-7")
	}
	expectDecoderExpectError(t, dec)
}

// newClientTestDecoder is newTestDecoder for a client, which decodes what a
// server sends.
func newClientTestDecoder(s string) *imapwire.Decoder {
	return imapwire.NewDecoder(bufio.NewReader(strings.NewReader(s)), imapwire.ConnSideClient)
}

var listExtraSPInputs = []string{"( a b)", "(a b )", "(a  b)", "(  a  b  )"}

func TestExpectListExtraSP(t *testing.T) {
	// Some servers send extra SPs in lists, e.g. "FLAGS (\Seen )" or "LIST ( \HasNoChildren)"
	for _, s := range listExtraSPInputs {
		dec := newClientTestDecoder(s + "\r\n")

		var items []string
		err := dec.ExpectList(func() error {
			var item string
			if !dec.ExpectAtom(&item) {
				return dec.Err()
			}
			items = append(items, item)
			return nil
		})
		if err != nil {
			t.Errorf("ExpectList(%q) = %v", s, err)
		} else if strings.Join(items, ",") != "a,b" || !dec.ExpectCRLF() {
			t.Errorf("ExpectList(%q) = %q, want [a b] then CRLF", s, items)
		}
	}
}

func TestDiscardValueNestedList(t *testing.T) {
	for _, s := range []string{"((a))", "(a (b))", "( (a) )"} {
		dec := newClientTestDecoder(s + "\r\n")
		if !dec.DiscardValue() || !dec.ExpectCRLF() {
			t.Errorf("DiscardValue(%q) = %v", s, dec.Err())
		}
	}
}

// The extra-SP leniency is for a client reading a server. A server decodes
// client commands to the grammar, so the same lists are syntax errors there.
func TestExpectListExtraSPServer(t *testing.T) {
	for _, s := range listExtraSPInputs {
		dec := newTestDecoder(s + "\r\n")
		err := dec.ExpectList(func() error {
			var item string
			if !dec.ExpectAtom(&item) {
				return dec.Err()
			}
			return nil
		})
		if err == nil {
			t.Errorf("server ExpectList(%q) = nil, want a syntax error", s)
			continue
		}
		expectDecoderExpectError(t, dec)
	}
}

// Tests by Ali Turkey, emersion/go-imap#828, f9d8372.
func TestQuotedInvalidEscape(t *testing.T) {
	dec := newTestDecoder(`"a\nb"` + "\r\n")

	var s string
	if dec.Quoted(&s) {
		t.Fatalf("Quoted() = true (%q), want false for an invalid escape sequence", s)
	}
	expectDecoderExpectError(t, dec)
}

func TestQuotedValidEscapes(t *testing.T) {
	dec := newTestDecoder(`"a\"b\\c"` + "\r\n")

	var s string
	if !dec.Quoted(&s) {
		t.Fatalf("Quoted() = false, want true (decoder error: %v)", dec.Err())
	}
	if want := `a"b\c`; s != want {
		t.Errorf("Quoted() = %q, want %q", s, want)
	}
}
