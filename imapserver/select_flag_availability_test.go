package imapserver_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/imapserver"
)

// A backend may return the same set of private flags on every selection.
type privateFlagSelectSession struct {
	imapserver.SessionIMAP4rev2
	data *imap.SelectData
}

func (s *privateFlagSelectSession) Select(ctx context.Context, name string, options *imap.SelectOptions) (*imap.SelectData, error) {
	data, err := s.SessionIMAP4rev2.Select(ctx, name, options)
	if err != nil {
		return nil, err
	}
	if s.data == nil {
		s.data = data
		s.data.ReadOnly = true
		s.data.Flags = []imap.Flag{imap.FlagSeen, imap.FlagDraft}
		s.data.PermanentFlags = []imap.Flag{imap.FlagSeen}
	}
	return s.data, nil
}

// RFC 9051 §§6.3.2–3. EXAMINE keeps visible flags but permits no
// permanent changes. READ-ONLY SELECT can still allow private flags.
func TestExamineHidesPrivatePermanentFlags(t *testing.T) {
	rc := newSearchRev2ConnWrapped(t, dualStackCaps(), func(s imapserver.Session) imapserver.Session {
		return &privateFlagSelectSession{SessionIMAP4rev2: s.(imapserver.SessionIMAP4rev2)}
	})
	for _, cmd := range []string{"SELECT", "EXAMINE", "SELECT"} {
		resp := rc.do(cmd + " INBOX")
		want := `[PERMANENTFLAGS (\Seen)]`
		if cmd == "EXAMINE" {
			want = "[PERMANENTFLAGS ()]"
		}
		if !strings.Contains(resp, want) || !strings.Contains(resp, `* FLAGS (\Seen \Draft)`) || !strings.Contains(resp, "[READ-ONLY]") {
			t.Errorf("%s expected READ-ONLY, both visible flags and %s, got:\n%s", cmd, want, resp)
		}
	}
}

// RFC 9051 §§7.1, 7.3.5. A writable mailbox supports the system flags
// even when no message currently has them. The wildcard is for keywords.
func TestSelectAvailableSystemFlags(t *testing.T) {
	rc := newSearchRev2Conn(t, dualStackCaps())
	rc.do("ENABLE IMAP4rev2")
	for _, populated := range []bool{false, true} {
		if populated {
			rc.appendOne("flags")
			rc.do(`STORE 1 +FLAGS.SILENT (\Seen Important)`)
		}
		resp := strings.ToLower(rc.do("SELECT INBOX"))
		for _, prefix := range []string{"* flags (", "[permanentflags ("} {
			_, tail, ok := strings.Cut(resp, prefix)
			value, _, closed := strings.Cut(tail, ")")
			if !ok || !closed {
				t.Fatalf("missing %s in %q", prefix, resp)
			}
			got := strings.Fields(value)
			want := []string{`\seen`, `\answered`, `\flagged`, `\deleted`, `\draft`}
			if populated {
				want = append(want, "important")
			}
			if prefix == "[permanentflags (" {
				want = append(want, `\*`)
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("%s got %v, want %v", prefix, got, want)
			}
		}
	}
}
