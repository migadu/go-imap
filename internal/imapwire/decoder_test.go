package imapwire

import (
	"bufio"
	"strings"
	"testing"
)

// TestDecoderMaxSizeText ensures a long unterminated line is rejected once
// MaxSize is exceeded, rather than buffered unboundedly (hostile-peer DoS).
func TestDecoderMaxSizeText(t *testing.T) {
	input := strings.Repeat("A", 1000) + "\r\n"
	dec := NewDecoder(bufio.NewReader(strings.NewReader(input)), ConnSideClient)
	dec.MaxSize = 10

	var s string
	if dec.Text(&s) {
		t.Fatal("Text() should fail once MaxSize is exceeded")
	}
	if dec.Err() == nil {
		t.Fatal("expected a decoder error after exceeding MaxSize")
	}
}

// TestDecoderResetCount ensures ResetCount makes MaxSize a per-unit budget on a
// reused (long-lived) decoder instead of a cumulative cap.
func TestDecoderResetCount(t *testing.T) {
	input := "AAAAA\r\nBBBBB\r\n"
	dec := NewDecoder(bufio.NewReader(strings.NewReader(input)), ConnSideClient)
	// Enough for one line + CRLF, but not for both lines cumulatively.
	dec.MaxSize = 8

	var s string
	if !dec.Text(&s) || s != "AAAAA" {
		t.Fatalf("first Text() = %q (err=%v); want AAAAA", s, dec.Err())
	}
	if !dec.CRLF() {
		t.Fatalf("CRLF() failed: %v", dec.Err())
	}

	dec.ResetCount()

	if !dec.Text(&s) || s != "BBBBB" {
		t.Fatalf("second Text() after ResetCount = %q (err=%v); want BBBBB", s, dec.Err())
	}
}

// RFC 9051 §9 allows a backslash to quote only DQUOTE or backslash.
// See emersion/go-imap#825, reported by @TurkishTM.
func TestQuotedEscapes(t *testing.T) {
	for _, tc := range []struct {
		side        ConnSide
		input, want string
		valid       bool
	}{
		{ConnSideServer, `"a\nb"`, "", false},
		{ConnSideServer, `"a\\b"`, `a\b`, true},
		{ConnSideServer, `"a\"b"`, `a"b`, true},
		{ConnSideClient, `"a\nb"`, "anb", true}, // Retain response leniency.
	} {
		dec := NewDecoder(bufio.NewReader(strings.NewReader(tc.input+"\r\n")), tc.side)
		var got string
		if ok := dec.Quoted(&got); ok != tc.valid || (ok && got != tc.want) || (!ok && dec.Err() == nil) {
			t.Errorf("side %v, Quoted(%s) = %q, ok=%v, err=%v", tc.side, tc.input, got, ok, dec.Err())
		}
	}
}

// A server that escapes more than RFC 9051 §9 allows must not change what the
// client reads: the backslash goes, the character after it stays.
func TestDecoderQuotedOverEscaped(t *testing.T) {
	tests := []struct {
		name string
		wire string
		want string
	}{
		{
			name: "valid escapes preserved",
			wire: `"a\"b\\c"`,
			want: `a"b\c`,
		},
		{
			name: "over-escaped apostrophe drops backslash",
			wire: `"Foo\'s"`,
			want: `Foo's`,
		},
		{
			name: "over-escaped mUTF-7 delimiters drop backslash",
			wire: `"Entw\&APw\-rfe"`,
			want: `Entw&APw-rfe`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dec := NewDecoder(bufio.NewReader(strings.NewReader(tc.wire+"\r\n")), ConnSideClient)
			var got string
			if !dec.ExpectString(&got) {
				t.Fatalf("ExpectString(%s) failed: %v", tc.wire, dec.Err())
			}
			if got != tc.want {
				t.Errorf("ExpectString(%s) = %q, want %q", tc.wire, got, tc.want)
			}
		})
	}
}
