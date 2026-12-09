package mailaddr

import (
	"strconv"
	"strings"

	"github.com/emersion/go-message/mail"
)

// parseNetMailList parses an address list with mail.ParseAddressList. A list it rejects
// that holds domain literals is parsed again with each literal stood in for by a dot-atom
// (standInDomainLiterals), every address then given its literal back as written. RFC 5322
// §3.4.1 allows any dtext in a domain literal; net/mail takes only an IP address, and
// which depends on the Go version (Go 1.26 rejects one tagged "IPv6:", Go 1.27 a bare
// IPv6 one), so without this a header's addresses would depend on the Go release that
// built the server. A list net/mail parses is returned as it is.
func parseNetMailList(list string) ([]*mail.Address, error) {
	addrs, err := mail.ParseAddressList(list)
	if err == nil || strings.IndexByte(list, '[') < 0 {
		return addrs, err
	}
	stood, prefix, literals, ok := standInDomainLiterals(list)
	if !ok {
		return addrs, err
	}
	standIns, standInErr := mail.ParseAddressList(stood)
	if standInErr != nil || !restoreDomainLiterals(standIns, prefix, literals) {
		return addrs, err
	}
	return standIns, nil
}

// standInDomainLiterals replaces every domain literal of list, a "[" after the "@" of an
// addr-spec (comments and white space between them allowed), with a dot-atom made of
// prefix, a counter and ".invalid", prefix being text that occurs nowhere in list. It
// returns which literal, as written, each stand-in replaces. ok is false when list has no
// literal, or a "[" that is not a well-formed one: not after an "@", unterminated, empty,
// or holding what is not dtext (white space, a quoted-pair, "[") or an "@", which net/mail
// does not take either. Brackets in comments and quoted strings are text.
func standInDomainLiterals(list string) (stood, prefix string, literals map[string]string, ok bool) {
	prefix = "domain-literal-"
	for strings.Contains(list, prefix) {
		prefix = "x" + prefix
	}
	var out strings.Builder
	start := 0
	prev := byte(0) // the last byte outside comments, quoted strings and white space
	for i := 0; i < len(list); i++ {
		switch c := list[i]; c {
		case ' ', '\t', '\r', '\n':
		case '(':
			end, closed := commentEnd(list, i)
			if !closed {
				return "", "", nil, false
			}
			i = end
		case '"':
			i, prev = skipQuotedString(list, i), c
		case '[':
			end := domainLiteralEnd(list, i)
			if prev != '@' || end < 0 {
				return "", "", nil, false
			}
			if literals == nil {
				literals = make(map[string]string)
			}
			standIn := prefix + strconv.Itoa(len(literals)) + ".invalid"
			literals[standIn] = list[i : end+1]
			out.WriteString(list[start:i])
			out.WriteString(standIn)
			start, i, prev = end+1, end, ']'
		default:
			prev = c
		}
	}
	if literals == nil {
		return "", "", nil, false
	}
	out.WriteString(list[start:])
	return out.String(), prefix, literals, true
}

// domainLiteralEnd returns the index of the "]" closing the domain literal opened at i,
// or -1 if it is not one of at least one dtext (RFC 5322 §3.4.1: printable US-ASCII but
// "[", "]" and "\"; RFC 6532 §3.2 adds UTF-8, which ParseList has validated) before it.
// An "@" is dtext but not taken: an address's domain follows its last "@" (ParseList, and
// backends that store "mailbox@host"), so one in the literal would move that split into
// it, "node@relay"@[a@b] reading as mailbox "node@relay@[a" at host "b]".
func domainLiteralEnd(s string, i int) int {
	for j := i + 1; j < len(s); j++ {
		switch c := s[j]; {
		case c == ']':
			if j == i+1 {
				return -1
			}
			return j
		case c >= 0x80, c >= '!' && c <= '~' && c != '[' && c != '\\' && c != '@':
		default:
			return -1
		}
	}
	return -1
}

// restoreDomainLiterals gives every address whose domain is a stand-in its literal back.
// It reports false, the stand-in parse not being the list's, unless each stand-in is the
// whole domain of one address: one that net/mail joined with the text after it
// ("[192.0.2.1].example") must not become an address the list does not have.
func restoreDomainLiterals(addrs []*mail.Address, prefix string, literals map[string]string) bool {
	restored := 0
	for _, a := range addrs {
		at := strings.LastIndexByte(a.Address, '@')
		domain := a.Address[at+1:]
		if literal, ok := literals[domain]; ok {
			a.Address = a.Address[:at+1] + literal
			restored++
		} else if strings.Contains(domain, prefix) {
			return false
		}
	}
	return restored == len(literals)
}
