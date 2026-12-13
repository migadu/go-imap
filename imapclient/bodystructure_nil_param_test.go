package imapclient

import (
	"bufio"
	"maps"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/internal/imapwire"
)

// Adapted from Lev Kavelin’s tests for emersion/go-imap#803 and #804.
func TestReadBodyFldParam(t *testing.T) {
	tests := []struct {
		name  string
		input string
		// want is the expected parameter map; nil means "no parameters".
		want map[string]string
		bad  bool
	}{
		{
			// mail.ru answers multipart bodies with NIL as the boundary value.
			name:  "NIL value",
			input: `("boundary" NIL)`,
			want:  nil,
		},
		{
			name:  "NIL value among quoted values",
			input: `("charset" "utf-8" "boundary" NIL "name" "a.txt")`,
			want:  map[string]string{"charset": "utf-8", "name": "a.txt"},
		},
		{
			name:  "mixed case NIL",
			input: `("name" nIl "filename" "NIL")`,
			want:  map[string]string{"filename": "NIL"},
		},
		{
			name:  "invalid atom",
			input: `("boundary" NILLY)`,
			bad:   true,
		},
		{
			name:  "unpaired key after NIL",
			input: `("boundary" NIL "name")`,
			bad:   true,
		},
		{
			name:  "quoted values",
			input: `("charset" "utf-8" "format" "flowed")`,
			want:  map[string]string{"charset": "utf-8", "format": "flowed"},
		},
		{
			name:  "empty value is kept",
			input: `("boundary" "")`,
			want:  map[string]string{"boundary": ""},
		},
		{
			// The grammar only allows NIL for the whole list, not for a key.
			name:  "NIL key",
			input: `(NIL "x")`,
			bad:   true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dec := imapwire.NewDecoder(bufio.NewReader(strings.NewReader(tc.input)), imapwire.ConnSideClient)

			params, err := readBodyFldParam(dec, &Options{})
			if tc.bad {
				if err == nil {
					t.Fatal("readBodyFldParam accepted an invalid list")
				}
				return
			}
			if err != nil {
				t.Fatalf("readBodyFldParam(%q): %v", tc.input, err)
			}
			if !maps.Equal(params, tc.want) {
				t.Fatalf("readBodyFldParam(%q) = %#v, want %#v", tc.input, params, tc.want)
			}
		})
	}
}

// The tail of a real BODYSTRUCTURE for a multipart/alternative message from
// mail.ru, fetched with a plain BODYSTRUCTURE item.
const mailruMultipart = `(("text" "plain" ("charset" "utf-8") NIL NIL "base64" 1596 0)` +
	`("text" "html" ("charset" "utf-8") NIL NIL "base64" 2560 0)` +
	` "alternative" ("boundary" NIL))`

func TestReadBodyMailruMultipart(t *testing.T) {
	dec := imapwire.NewDecoder(bufio.NewReader(strings.NewReader(mailruMultipart)), imapwire.ConnSideClient)

	bs, err := readBody(dec, &Options{})
	if err != nil {
		t.Fatalf("readBody on a mail.ru multipart: %v", err)
	}
	mp, ok := bs.(*imap.BodyStructureMultiPart)
	if !ok {
		t.Fatalf("readBody returned %T, want *imap.BodyStructureMultiPart", bs)
	}
	if !strings.EqualFold(mp.Subtype, "alternative") {
		t.Errorf("subtype = %q, want alternative", mp.Subtype)
	}
	if len(mp.Children) != 2 {
		t.Fatalf("children = %d, want 2", len(mp.Children))
	}
	if mp.Extended == nil {
		t.Fatal("missing multipart extension")
	}
	if _, ok := mp.Extended.Params["boundary"]; ok {
		t.Error("unexpected boundary parameter")
	}
}
