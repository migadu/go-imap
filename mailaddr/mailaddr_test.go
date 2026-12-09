package mailaddr_test

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/emersion/go-message/mail"

	"github.com/migadu/go-imap"
	"github.com/migadu/go-imap/mailaddr"
)

func addr(name, mailbox, host string) imap.Address {
	return imap.Address{Name: name, Mailbox: mailbox, Host: host}
}
func routed(route, name, mailbox, host string) imap.Address {
	return imap.Address{Name: name, Mailbox: mailbox, Host: host, Route: route}
}
func group(name string) imap.Address { return imap.Address{Mailbox: name} }

var groupEnd = imap.Address{}

type listCase struct {
	name, value string
	want        []imap.Address
}

func runListCases(t *testing.T, cases []listCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mailaddr.ParseList(tc.value)
			if err != nil {
				t.Fatalf("ParseList(%q): %v", tc.value, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("ParseList(%q)\n got %+v\nwant %+v", tc.value, got, tc.want)
			}
		})
	}
}

// RFC 5322 §3.4 groups keep their name and bounds: a start entry with the decoded name
// as its mailbox, the members, an end entry (RFC 3501 §7.4.2); an empty group is a start
// directly followed by its end.
func TestParseListGroups(t *testing.T) {
	runListCases(t, []listCase{
		// imaptest fetch-envelope.mbox, message 4.
		{"two groups", "group: g1@d1.org, g2@d2.org;, group2: g3@d3.org;", []imap.Address{
			group("group"), addr("", "g1", "d1.org"), addr("", "g2", "d2.org"), groupEnd,
			group("group2"), addr("", "g3", "d3.org"), groupEnd,
		}},
		{"empty groups, one holding only a comment", "group:;, group2: (foo) ;",
			[]imap.Address{group("group"), groupEnd, group("group2"), groupEnd}},
		{"undisclosed-recipients", "undisclosed-recipients:;", []imap.Address{group("undisclosed-recipients"), groupEnd}},
		{"addresses around a group", "Plain <plain@example.com>, team: a@example.com, B <b@example.com>;, last@example.com", []imap.Address{
			addr("Plain", "plain", "example.com"),
			group("team"), addr("", "a", "example.com"), addr("B", "b", "example.com"), groupEnd,
			addr("", "last", "example.com"),
		}},
		{"quoted, commented and encoded group names", `"Team: A" (x) :a@example.com;, =?utf-8?q?Caf=C3=A9?= list:;`, []imap.Address{
			group("Team: A"), addr("", "a", "example.com"), groupEnd,
			group("Café list"), groupEnd,
		}},
		{"colon in a display name or a comment is no group", `"Re: x" <a@example.com>, b@example.com (c: d)`,
			[]imap.Address{addr("Re: x", "a", "example.com"), addr("c: d", "b", "example.com")}},
		{"an address in two groups is in both", "g: a@example.com;, h: a@example.com;", []imap.Address{
			group("g"), addr("", "a", "example.com"), groupEnd,
			group("h"), addr("", "a", "example.com"), groupEnd,
		}},
		{"a repeated address is listed each time", "a@example.com, A <a@example.com>",
			[]imap.Address{addr("", "a", "example.com"), addr("A", "a", "example.com")}},
	})
}

// A group's name is decoded as an address's display name is: quoted text stays as it is,
// RFC 2047 encoded-words are decoded only outside quotes, every atom or quoted string is
// a word. A name that is not a phrase is read leniently rather than losing the group,
// and a name without a word is no name.
func TestParseListGroupNames(t *testing.T) {
	member := addr("", "a", "example.com")
	named := func(name string) []imap.Address { return []imap.Address{group(name), member, groupEnd} }
	runListCases(t, []listCase{
		{"quoted encoded-looking word", `"=?utf-8?q?literal?=": a@example.com;`, named("=?utf-8?q?literal?=")},
		{"quoted and encoded words", `"=?utf-8?q?literal?=" =?utf-8?q?real?= : a@example.com;`, named("=?utf-8?q?literal?= real")},
		{"adjacent encoded words", "=?utf-8?q?Caf=C3=A9?= =?utf-8?q?_team?= : a@example.com;", named("Café team")},
		{"quoted spaces", `"two  words": a@example.com;`, named("two  words")},
		{"UTF-8 spaces are name data", " Team : a@example.com;", named(" Team ")},
		{"comments around the phrase", `(before) "Team Name" (after): a@example.com;`, named("Team Name")},
		{"adjacent quoted words", `"A""B": a@example.com;`, named("A B")},
		{"atom before a quoted word", `A"B": a@example.com;`, named("A B")},
		{"atom after a quoted word", `"A"B: a@example.com;`, named("A B")},
		{"name with a dot", "Mr. X: a@example.com;", named("Mr. X")},
		{"an at-sign in the name", `"b@z": a@example.com;`, named("b@z")},
		// Not phrases: read leniently.
		{"unquoted at-sign", "a@b: a@example.com;", named("a@b")},
		{"only quoted white space", `"  ": a@example.com;`, named("  ")},
		{"encoded-words that do not decode", "=?utf8?B??= =?0?B??=: a@example.com;", named("=?utf8?B??= =?0?B??=")},
	})
	// No word: no name, no group; the value is parsed flat, and here is no address list.
	for _, value := range []string{`"""":;`, `"" (c) "": a@example.com;`, "=?utf-8?q??=: a@example.com;"} {
		if got, err := mailaddr.ParseList(value); err == nil && slices.ContainsFunc(got, func(a imap.Address) bool { return a.IsGroupStart() || a.IsGroupEnd() }) {
			t.Errorf("ParseList(%q) = %+v, want no group", value, got)
		}
	}
}

// A group name that is a phrase is the display name the address parser gives the same
// phrase in front of an address, also where that is surprising: an empty quoted string is
// a word, an encoded-word is decoded only as a whole atom, and one that does not decode
// (an unknown charset, an empty payload) is read as it is in a display name.
func TestParseListGroupNameIsADisplayName(t *testing.T) {
	for _, phrase := range []string{
		"Team", "Team Name", `"Team Name"`, `"A""B"`, `A"B"`, `0 ""`, `"" 0 ""`, "Mr. X", "=?utf-8?q?Caf=C3=A9?= list",
		`"=?utf-8?q?literal?=" =?utf-8?q?real?=`, "=?utf-8?q?a?==?utf-8?q?b?=", "x=?utf-8?q?a?=y", "=? utf8?q?0?=",
		"00 =?x-unknown?q?abc?=", "00 =?0?B??=", "00 =?0?q?0?=", "=?utf-8?q?ab=80c?= team", "\u00a0Team\u00a0",
	} {
		t.Run(phrase, func(t *testing.T) {
			named, err := mail.ParseAddress(phrase + " <named@example.invalid>")
			if err != nil {
				t.Fatalf("not a display name: %v", err)
			}
			want := mailaddr.Sanitize(named.Name)
			got, err := mailaddr.ParseList(phrase + ": a@example.com;")
			if err != nil || len(got) != 3 || !got[0].IsGroupStart() || got[0].Mailbox != want {
				t.Errorf("ParseList(%q: a@example.com;) = %+v, %v; want a group named %q", phrase, got, err, want)
			}
		})
	}
}

// A value that is not well-formed group syntax keeps the flat parse mail.ParseAddressList
// gives it, without group entries.
func TestParseListMalformedGroupsParseFlat(t *testing.T) {
	for _, value := range []string{
		"g: a@example.com",                  // unterminated
		"g: h: a@example.com;;",             // nested
		"a@example.com; b@example.com",      // ';' outside a group
		": a@example.com;",                  // no group name
		"g: not an address;, b@example.com", // a member that does not parse
	} {
		t.Run(value, func(t *testing.T) {
			var want []imap.Address
			flat, flatErr := mail.ParseAddressList(value)
			for _, a := range flat {
				at := strings.LastIndexByte(a.Address, '@')
				want = append(want, addr(a.Name, a.Address[:at], a.Address[at+1:]))
			}
			got, err := mailaddr.ParseList(value)
			if (err != nil) != (flatErr != nil) || !slices.Equal(got, want) {
				t.Errorf("ParseList(%q) = %+v, %v; want the flat parse %+v, %v", value, got, err, want, flatErr)
			}
		})
	}
}

// Colons in a bare IPv6 domain literal are part of its address, also when that address
// precedes or belongs to a group. An escaped closing bracket or an unterminated literal
// must not turn the following colon into a group delimiter.
func TestParseListDomainLiterals(t *testing.T) {
	runListCases(t, []listCase{
		{"before a group", "outside@[2001:db8::1], team: inside@example.com;", []imap.Address{
			addr("", "outside", "[2001:db8::1]"), group("team"), addr("", "inside", "example.com"), groupEnd,
		}},
		{"in a group", "team: inside@[2001:db8::1];", []imap.Address{group("team"), addr("", "inside", "[2001:db8::1]"), groupEnd}},
		{"mixed", `outside@[::1] (a comment:;), "A:B": <inside@[2001:db8::2]>;, tail@[::3]`, []imap.Address{
			addr("a comment:;", "outside", "[::1]"), group("A:B"), addr("", "inside", "[2001:db8::2]"), groupEnd, addr("", "tail", "[::3]"),
		}},
	})
	for _, value := range []string{
		`outside@[2001:db8::1, team: inside@example.com;`,
		`outside@[2001:db8::1\], team: inside@example.com;`,
	} {
		if got, err := mailaddr.ParseList(value); err == nil {
			t.Errorf("ParseList(%q) = %+v, want an error", value, got)
		}
	}
}

// RFC 5322 §3.4.1: a domain literal is "[" dtext "]", its host as written, whatever its
// dtext. net/mail takes only an IP address there, and which depends on the Go version:
// Go 1.26 rejects one tagged "IPv6:" (RFC 5321 §4.1.3), Go 1.27 a bare IPv6 one. Either
// rejection cost the header every address, not just that one.
func TestParseListDomainLiteralForms(t *testing.T) {
	runListCases(t, []listCase{
		{"bare IPv4", "user@[192.0.2.1]", []imap.Address{addr("", "user", "[192.0.2.1]")}},
		{"bare IPv6", "user@[2001:db8::1]", []imap.Address{addr("", "user", "[2001:db8::1]")}},
		{"IPv6 tag", "user@[IPv6:2001:db8::1]", []imap.Address{addr("", "user", "[IPv6:2001:db8::1]")}},
		{"other dtext", "user@[example.com]", []imap.Address{addr("", "user", "[example.com]")}},
		{"internationalized dtext", "user@[bücher.example]", []imap.Address{addr("", "user", "[bücher.example]")}},
		{"display name", "Real Name <user@[IPv6:2001:db8::1]>", []imap.Address{addr("Real Name", "user", "[IPv6:2001:db8::1]")}},
		{"trailing comment is the name", "user@[2001:db8::1] (Name)", []imap.Address{addr("Name", "user", "[2001:db8::1]")}},
		{"every address of the list kept", "a@example.com, b@[2001:db8::1], c@[IPv6:2001:db8::2]", []imap.Address{
			addr("", "a", "example.com"), addr("", "b", "[2001:db8::1]"), addr("", "c", "[IPv6:2001:db8::2]"),
		}},
		{"comments around the at-sign", "<user (c) @ (c) [2001:db8::1]>", []imap.Address{addr("", "user", "[2001:db8::1]")}},
		{"group members", "team: a@[IPv6:2001:db8::1], b@[2001:db8::2];", []imap.Address{
			group("team"), addr("", "a", "[IPv6:2001:db8::1]"), addr("", "b", "[2001:db8::2]"), groupEnd,
		}},
		{"route", "<@[IPv6:2001:db8::1]:user@[IPv6:2001:db8::2]>", []imap.Address{routed("@[IPv6:2001:db8::1]", "", "user", "[IPv6:2001:db8::2]")}},
		{"a domain like the stand-in for a literal", "a@domain-literal-0.invalid, b@[2001:db8::1]", []imap.Address{
			addr("", "a", "domain-literal-0.invalid"), addr("", "b", "[2001:db8::1]"),
		}},
	})
	for _, value := range []string{
		"user@[2001:db8::1",
		"user@[]",
		"user@[2001:db8 ::1]",
		`user@[a\]b]`,
		"user@[a[b]",
		"user@[2001:db8::1].example",
		"user@[2001:db8::1]x",
		"[192.0.2.1] <user@example.com>",
	} {
		t.Run(value, func(t *testing.T) {
			if got, err := mailaddr.ParseList(value); err == nil {
				t.Errorf("ParseList(%q) = %+v, want an error", value, got)
			}
		})
	}
}

// An address's domain follows the last '@' of its address (ParseList, and backends
// that store "mailbox@host" and split it again), so a domain literal holding an '@'
// would move that split into the literal: "node@relay"@[a@b] would read as mailbox
// "node@relay@[a" at host "b]". No Go version's net/mail takes such a literal either.
func TestParseListDomainLiteralAtSign(t *testing.T) {
	for _, value := range []string{
		"user@[a@b]",
		`"node@relay"@[a@b]`,
		"user@[@]",
		"Name <user@[IPv6:2001:db8::1@x]>",
		"team: user@[a@b];",
		"a@example.com, b@[a@b]",
		"<user (c) @ (c) [a@b]>",
	} {
		t.Run(value, func(t *testing.T) {
			if got, err := mailaddr.ParseList(value); err == nil {
				t.Errorf("ParseList(%q) = %+v, want an error", value, got)
			}
			if got, err := mailaddr.ParseListLenient(value); err == nil {
				t.Errorf("ParseListLenient(%q) = %+v, want an error", value, got)
			}
		})
	}
}

// RFC 5322 §3.4.1: the dot-atoms of an addr-spec may have comments and folding white
// space around them, which net/mail rejects. A list net/mail parses is unchanged, a
// trailing comment still being the display name there.
func TestParseListAddrSpecCFWS(t *testing.T) {
	runListCases(t, []listCase{
		{"imaptest search-addresses message 3", "<user-from (comment)@ (comment) domain.org>", []imap.Address{addr("", "user-from", "domain.org")}},
		{"bare addr-spec with comments", "user-from (comment)@ (comment) domain.org", []imap.Address{addr("", "user-from", "domain.org")}},
		{"display name kept", "Real Name <user (c) @ example.com>", []imap.Address{addr("Real Name", "user", "example.com")}},
		{"comment inside the angle brackets after the domain", "<user@example.com (c)>", []imap.Address{addr("", "user", "example.com")}},
		{"nested comment and escaped paren", "<user (a (b) \\) c)@example.com>", []imap.Address{addr("", "user", "example.com")}},
		{"other addresses of the list kept", "a@example.com, <b (c)@example.org>", []imap.Address{addr("", "a", "example.com"), addr("", "b", "example.org")}},
		{"quoted local part keeps its parens and at-sign", `"x (y) @z" (c) @ example.com`, []imap.Address{addr("", "x (y) @z", "example.com")}},
		{"in a group", "team: inside (comment)@ (comment) example.com;", []imap.Address{group("team"), addr("", "inside", "example.com"), groupEnd}},
		{"unchanged: trailing comment is the name", "user-from@domain.org (RealFrom)", []imap.Address{addr("RealFrom", "user-from", "domain.org")}},
		{"unchanged: plain name-addr", "RealFrom <user-from@domain.org>", []imap.Address{addr("RealFrom", "user-from", "domain.org")}},
	})
}

// The local part is unquoted and may hold an '@'; the domain follows the last one.
func TestParseListQuotedLocalPart(t *testing.T) {
	runListCases(t, []listCase{
		{"quoted at-sign", `"a@b"@example.com`, []imap.Address{addr("", "a@b", "example.com")}},
		{"quoted at-sign with a name", `Name <"a@b"@example.com>`, []imap.Address{addr("Name", "a@b", "example.com")}},
		{"quoted quote", `"q\"uo"@example.com`, []imap.Address{addr("", `q"uo`, "example.com")}},
		{"encoded display name is decoded", "=?utf-8?q?Caf=C3=A9?= <a@example.com>", []imap.Address{addr("Café", "a", "example.com")}},
		{"internationalized domain", "user@bücher.example", []imap.Address{addr("", "user", "bücher.example")}},
	})
}

// RFC 5322 §4.4 obs-route: the address is kept and its route reported in canonical form,
// every hop as "@" domain joined by ",", without CFWS or empty list elements, each route
// with its own address.
func TestParseListSourceRoutes(t *testing.T) {
	runListCases(t, []listCase{
		{"imaptest fetch-envelope", "<@route:user@domain>", []imap.Address{routed("@route", "", "user", "domain")}},
		{"multiple hops", "<@first,@second:user@domain>", []imap.Address{routed("@first,@second", "", "user", "domain")}},
		{"display name", "Real Name <@route:user@domain>", []imap.Address{routed("@route", "Real Name", "user", "domain")}},
		{"encoded display name", "=?utf-8?q?Caf=C3=A9?= <@route:user@domain>", []imap.Address{routed("@route", "Café", "user", "domain")}},
		{"comments and mailbox CFWS", "Real Name < (before) @first (hop) , (between) @second : user (local) @ domain >",
			[]imap.Address{routed("@first,@second", "Real Name", "user", "domain")}},
		{"comments in hop domain", "<@first (c) . (c) example, @second:user@domain>", []imap.Address{routed("@first.example,@second", "", "user", "domain")}},
		{"folding white space", "<\r\n @first,\r\n\t@second:user@domain>", []imap.Address{routed("@first,@second", "", "user", "domain")}},
		{"empty route elements", "<, (before) , @first,, (between) @second, :user@domain>", []imap.Address{routed("@first,@second", "", "user", "domain")}},
		{"domain literals", "<@[2001:db8::1],@[192.0.2.1]:user@[2001:db8::2]>", []imap.Address{routed("@[2001:db8::1],@[192.0.2.1]", "", "user", "[2001:db8::2]")}},
		{"quoted pair in hop literal", `<@[x\]y]:user@domain>`, []imap.Address{routed(`@[x\]y]`, "", "user", "domain")}},
		{"quoted local part", `<@route:"x:y@z"@domain>`, []imap.Address{routed("@route", "", "x:y@z", "domain")}},
		{"quoted display name route text", `"Name: <@fake:other@domain>" <@route:user@domain>`,
			[]imap.Address{routed("@route", "Name: <@fake:other@domain>", "user", "domain")}},
		{"comment route text", "Name (not <@fake:other@domain>) <@route:user@domain>", []imap.Address{routed("@route", "Name", "user", "domain")}},
		{"mixed list", "plain@domain,, <@first:one@domain>, Two <two@domain>, <@second,@third:three@domain>", []imap.Address{
			addr("", "plain", "domain"), routed("@first", "", "one", "domain"), addr("Two", "two", "domain"), routed("@second,@third", "", "three", "domain"),
		}},
		{"group members and the addresses around the group", "<@a:before@domain>, team: one@domain, <@b:two@domain>;, <@c:after@domain>", []imap.Address{
			routed("@a", "", "before", "domain"), group("team"), addr("", "one", "domain"), routed("@b", "", "two", "domain"), groupEnd,
			routed("@c", "", "after", "domain"),
		}},
		{"a route does not end the group early", "Team: <@route (not > end):user@domain>;", []imap.Address{group("Team"), routed("@route", "", "user", "domain"), groupEnd}},
		{"a hop literal does not end the group early", "Team: <@[route>literal]:user@domain>;", []imap.Address{group("Team"), routed("@[route>literal]", "", "user", "domain"), groupEnd}},
		{"internationalized hop", "<@bücher.example:user@bücher.example>", []imap.Address{routed("@bücher.example", "", "user", "bücher.example")}},
	})
}

// Only a well-formed route is cut out; anything else is still not an address list.
func TestParseListMalformedSourceRoutes(t *testing.T) {
	for _, value := range []string{
		"<@:user@domain>",
		"<route:user@domain>",
		"<@first,second:user@domain>",
		"<@first @second:user@domain>",
		"<@first..example:user@domain>",
		"<@first.:user@domain>",
		"<@first words:user@domain>",
		"<@first;:user@domain>",
		"<@\"first\":user@domain>",
		"<@first:user@domain",
		"<@first:>",
		"<@first:not-an-address>",
		"<@first:other:user@domain>",
		"<@first (unfinished:user@domain>",
		"<@[unfinished:user@domain>",
		"<@[escaped\\]:user@domain>",
		"<@first\n:user@domain>",
		"<@first\r\n:user@domain>",
		"<@route\x80.example:user@domain>",
		"<(route\xff) @route:user@domain>",
	} {
		t.Run(value, func(t *testing.T) {
			if got, err := mailaddr.ParseList(value); err == nil {
				t.Errorf("ParseList(%q) = %+v, want an error", value, got)
			}
		})
	}
}

// Taken as written, invalid UTF-8 in a route, in a hop, a literal, a comment or after a
// backslash, is not part of a route: it must not become an address by being cut out with
// one. ParseListLenient removes the bytes first, like anywhere else in the header.
func TestParseListMalformedUTF8SourceRoute(t *testing.T) {
	for _, encoding := range []struct{ name, bytes string }{
		{"isolated continuation", "\x80"},
		{"truncated", "\xe2\x82"},
		{"overlong", "\xc0\xaf"},
		{"surrogate", "\xed\xa0\x80"},
		{"out of range", "\xf4\x90\x80\x80"},
	} {
		for _, context := range []struct{ name, before, after string }{
			{"atom", "<@route", ".example:user@domain>"},
			{"literal", "<@[route", "]:user@domain>"},
			{"leading comment", "<(route", ") @route:user@domain>"},
			{"comment", "<@route (route", "):user@domain>"},
			{"quoted pair in literal", "<@[route\\", "]:user@domain>"},
			{"quoted pair in comment", "<@route (route\\", "):user@domain>"},
		} {
			t.Run(encoding.name+"/"+context.name, func(t *testing.T) {
				value := context.before + encoding.bytes + context.after
				if got, err := mailaddr.ParseList(value); err == nil {
					t.Errorf("ParseList(%q) = %+v, want an error", value, got)
				}
				lenient, lenientErr := mailaddr.ParseListLenient(value)
				clean, cleanErr := mailaddr.ParseList(context.before + context.after)
				if !slices.Equal(lenient, clean) || (lenientErr != nil) != (cleanErr != nil) {
					t.Errorf("ParseListLenient(%q) = %+v, %v; want the parse without the bytes, %+v, %v", value, lenient, lenientErr, clean, cleanErr)
				}
			})
		}
	}
}

// Sanitize removes exactly the bytes that are not text, and ParseListLenient is the parse
// of what is left.
func TestSanitizeAndParseListLenient(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"plain <a@example.com>", "plain <a@example.com>"},
		{"caf\xe9@example.com", "caf@example.com"},
		{"Na\x80me <us\x00er@example.com>", "Name <user@example.com>"},
		{"J\xc3 \xe2\x82 <j@example.com>", "J  <j@example.com>"},
		{"\xed\xa0\x80\xf4\x90\x80\x80\xc0\xafx", "x"},
		{"\uFFFD Füße 例え 𐐀", "\uFFFD Füße 例え 𐐀"},
		{"\x00", ""},
		{"", ""},
	} {
		if got := mailaddr.Sanitize(tc.in); got != tc.want {
			t.Errorf("Sanitize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	runLenient := func(value string, want []imap.Address) {
		t.Helper()
		got, err := mailaddr.ParseListLenient(value)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("ParseListLenient(%q) = %+v, %v; want %+v", value, got, err, want)
		}
		if _, err := mailaddr.ParseList(value); err == nil {
			t.Errorf("ParseList(%q) parses the value as written", value)
		}
	}
	runLenient("caf\xe9@example.com", []imap.Address{addr("", "caf", "example.com")})
	runLenient("Na\x80me <user@example.com>, pl\xffain@example.com", []imap.Address{addr("Name", "user", "example.com"), addr("", "plain", "example.com")})
	runLenient("te\xc0am: a@example.com;", []imap.Address{group("team"), addr("", "a", "example.com"), groupEnd})
	runLenient("<@route\x80.example:user@domain>", []imap.Address{routed("@route.example", "", "user", "domain")})
}

// What is not an address list is an error, so a caller can tell it from a list without
// addresses (an empty group).
func TestParseListErrors(t *testing.T) {
	for _, value := range []string{"", "   ", "not an address", "a@", "<>", ",,", "(comment)", "(a: b)", "(unterminated: comment", " , (a:b) ,"} {
		if got, err := mailaddr.ParseList(value); err == nil {
			t.Errorf("ParseList(%q) = %+v, want an error", value, got)
		}
	}
	if got, err := mailaddr.ParseList("undisclosed-recipients:;"); err != nil || len(got) != 2 {
		t.Errorf("an empty group = %+v, %v; want its start and end", got, err)
	}
}

// A decoded name is text: an encoded-word that decodes to invalid UTF-8 or a NUL leaves
// neither in Name.
func TestParseListDecodedNamesAreText(t *testing.T) {
	runListCases(t, []listCase{
		{"invalid UTF-8 from an encoded-word", "=?utf-8?q?ab=80c?= <a@example.com>", []imap.Address{addr("abc", "a", "example.com")}},
		{"NUL from an encoded-word", "=?utf-8?q?ab=00c?= <a@example.com>", []imap.Address{addr("abc", "a", "example.com")}},
		{"in a group name", "=?utf-8?q?te=80am?=: a@example.com;", []imap.Address{group("team"), addr("", "a", "example.com"), groupEnd}},
	})
}

// wholeHost reports whether host is a whole domain: not empty, without an '@', and a
// domain literal only as a whole ("[...]"). Mailbox and host then split at the last '@'
// of "mailbox@host" as ParseList split them.
func wholeHost(host string) bool {
	return host != "" && strings.IndexByte(host, '@') < 0 && strings.HasPrefix(host, "[") == strings.HasSuffix(host, "]")
}

// FuzzParseList: no input panics; lenient parsing preserves successful strict parses
// of sanitized values and returns text; every entry is an address (mailbox and host, the
// host a whole domain, so the address splits at its last '@'), a group
// start (mailbox only) or a group end, with starts and ends paired and not nested; and a
// value net/mail parses gives the addresses net/mail gives, in order, with its display
// names when the value has no group.
func FuzzParseList(f *testing.F) {
	for _, seed := range []string{
		"a@example.com", "A <a@example.com>, b@example.com (B)", "group: g1@d1.org, g2@d2.org;, group2: g3@d3.org;",
		"undisclosed-recipients:;", `"Team: A" (x) :a@example.com;, =?utf-8?q?Caf=C3=A9?= list:;`, "<@first,@second:user@domain>",
		"Real Name < (before) @first (hop) , (between) @second : user (local) @ domain >", "<user (c)@ (c) example.com>",
		`"a@b"@example.com`, "team: a@[2001:db8::1];", "<@bücher.example:user@domain>", "a@b: x@y;", `"""":;`, "g: h: a@example.com;;",
		"=?utf-8?q?ab=80c?= <a@example.com>", "x@y, , ,", "<@[x\\]y]:user@domain>", "a@example.com; b@example.com",
		"caf\xe9@example.com", "Na\x80me <us\x00er@example.com>", "<@route\x80.example:user@domain>", "te\xc0am: a@example.com;",
		"user@example.com (na\x80me)", "<user (c\x80) @ example.com>", "team (na\x00me): a@example.com;",
		"user@example.com (unterminated", "a@example.com, b@example.com (unclosed", "team: a@example.com; (unterminated",
		`"user (team)"@example.com (unclosed`, "<@[hop(route]:user@example.com> (unclosed",
		"user@[IPv6:2001:db8::1], b@[2001:db8::2] (B)", "<user (c) @ (c) [example.com]>", "user@[2001:db8::1].example",
		"a@domain-literal-0.invalid, b@[::1]", "[192.0.2.1] <user@example.com>", `"node@relay"@[a@b]`, "user@[a@b]",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		// Sanitation is idempotent, and lenient recovery must not change a value
		// that already parses successfully after sanitation.
		clean := mailaddr.Sanitize(value)
		if !utf8.ValidString(clean) || strings.IndexByte(clean, 0) >= 0 || mailaddr.Sanitize(clean) != clean {
			t.Fatalf("Sanitize(%q) = %q is not clean text", value, clean)
		}
		lenient, lenientErr := mailaddr.ParseListLenient(value)
		strict, strictErr := mailaddr.ParseList(clean)
		if strictErr == nil && (lenientErr != nil || !slices.Equal(lenient, strict)) {
			t.Fatalf("ParseListLenient(%q) = %+v, %v; ParseList(Sanitize) = %+v, %v", value, lenient, lenientErr, strict, strictErr)
		}
		if strictErr == nil {
			recovered, recoveryErr := mailaddr.ParseListLenient(clean + " (")
			if recoveryErr != nil || !slices.Equal(recovered, strict) {
				t.Fatalf("ParseListLenient(%q + unclosed comment) = %+v, %v; want %+v", clean, recovered, recoveryErr, strict)
			}
		}
		cleanLenient, cleanLenientErr := mailaddr.ParseListLenient(clean)
		if !slices.Equal(lenient, cleanLenient) || (lenientErr != nil) != (cleanLenientErr != nil) {
			t.Fatalf("ParseListLenient(%q) differs after sanitation", value)
		}
		inLenientGroup := false
		for _, e := range lenient {
			if !utf8.ValidString(e.Name+e.Mailbox+e.Host+e.Route) || strings.IndexByte(e.Name+e.Mailbox+e.Host+e.Route, 0) >= 0 {
				t.Fatalf("ParseListLenient(%q): entry %+v is not text", value, e)
			}
			switch {
			case e.IsGroupStart():
				if inLenientGroup || e.Name != "" || e.Route != "" {
					t.Fatalf("ParseListLenient(%q): bad group start %+v", value, e)
				}
				inLenientGroup = true
			case e.IsGroupEnd():
				if !inLenientGroup || e != (imap.Address{}) {
					t.Fatalf("ParseListLenient(%q): bad group end %+v", value, e)
				}
				inLenientGroup = false
			default:
				if e.Mailbox == "" || !wholeHost(e.Host) {
					t.Fatalf("ParseListLenient(%q): incomplete address %+v", value, e)
				}
			}
		}
		if inLenientGroup {
			t.Fatalf("ParseListLenient(%q): unterminated group", value)
		}

		entries, err := mailaddr.ParseList(value)
		if !utf8.ValidString(value) || strings.IndexByte(value, 0) >= 0 {
			if err == nil || len(entries) != 0 {
				t.Fatalf("ParseList(%q) = %+v, %v; want no entries and an error for invalid raw text", value, entries, err)
			}
			return
		}
		var flat []imap.Address
		inGroup := false
		for _, e := range entries {
			switch {
			case e.IsGroupStart():
				if inGroup || e.Name != "" || e.Route != "" {
					t.Fatalf("ParseList(%q): bad group start %+v in %+v", value, e, entries)
				}
				inGroup = true
			case e.IsGroupEnd():
				if !inGroup || e != (imap.Address{}) {
					t.Fatalf("ParseList(%q): bad group end %+v in %+v", value, e, entries)
				}
				inGroup = false
			default:
				if e.Mailbox == "" || !wholeHost(e.Host) {
					t.Fatalf("ParseList(%q): entry %+v is neither an address nor a group marker", value, e)
				}
				flat = append(flat, e)
			}
		}
		if inGroup {
			t.Fatalf("ParseList(%q): unterminated group in %+v", value, entries)
		}
		want, mailErr := mail.ParseAddressList(value)
		if mailErr != nil {
			return
		}
		if err != nil {
			t.Fatalf("ParseList(%q): %v, but net/mail parses it to %v", value, err, want)
		}
		if len(flat) != len(want) {
			t.Fatalf("ParseList(%q) has %d addresses %+v, net/mail %d %v", value, len(flat), flat, len(want), want)
		}
		for i, a := range want {
			if got := flat[i].Mailbox + "@" + flat[i].Host; got != a.Address || flat[i].Route != "" {
				t.Fatalf("ParseList(%q): address %d is %+v, net/mail has %q", value, i, flat[i], a.Address)
			}
			// A group member is parsed on its own, where net/mail takes a trailing comment
			// for the display name, which it does not inside a group.
			if wantName := strings.ReplaceAll(strings.ToValidUTF8(a.Name, ""), "\x00", ""); len(flat) == len(entries) && flat[i].Name != wantName {
				t.Fatalf("ParseList(%q): address %d has name %q, net/mail %q", value, i, flat[i].Name, a.Name)
			}
		}
	})
}
