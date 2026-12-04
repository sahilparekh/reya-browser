package vault

import (
	"regexp"
	"strings"
)

// PartKind is the kind of one part of a text with placeholders.
type PartKind uint8

// Part kinds.
const (
	PartLiteral PartKind = iota // plain text
	PartSecret                  // <secret>NAME</secret> or <secret>NAME.username|password</secret>
	PartTOTP                    // <totp>NAME</totp>
)

// Part is one piece of a parsed text.
type Part struct {
	Kind  PartKind
	Text  string // the literal text (PartLiteral)
	Name  string // canonical secret name (PartSecret, PartTOTP)
	Field string // "", "username" or "password" (PartSecret)
}

var (
	// strictTag matches the exact placeholder syntax.
	strictTag = regexp.MustCompile(`<secret>([^<>]*)</secret>|<totp>([^<>]*)</totp>`)
	// looseTag finds anything that looks like a placeholder tag. It is deliberately
	// looser than the valid syntax, so near-misses are refused instead of being typed
	// or sent somewhere as literal text.
	looseTag = regexp.MustCompile(`(?i)<\s*/?\s*(secret|totp)\s*>`)
)

// HasPlaceholder reports whether s contains something that looks like a placeholder
// tag, valid or not. Request scanners use it to refuse placeholders outside the
// fields that accept them.
func HasPlaceholder(s string) bool {
	return strings.IndexByte(s, '<') >= 0 && looseTag.MatchString(s)
}

// ParsePlaceholders splits text into literal and placeholder parts. A malformed tag,
// a bad name or an unknown field fails with SECRET_PLACEHOLDER_INVALID; the error
// never quotes the text.
func ParsePlaceholders(text string) ([]Part, error) {
	if !HasPlaceholder(text) {
		return []Part{{Kind: PartLiteral, Text: text}}, nil
	}
	var parts []Part
	addLiteral := func(s string) error {
		if s == "" {
			return nil
		}
		if looseTag.MatchString(s) {
			return newErr(CodePlaceholderInvalid, "malformed placeholder tag")
		}
		parts = append(parts, Part{Kind: PartLiteral, Text: s})
		return nil
	}
	last := 0
	for _, m := range strictTag.FindAllStringSubmatchIndex(text, -1) {
		if err := addLiteral(text[last:m[0]]); err != nil {
			return nil, err
		}
		last = m[1]
		if m[2] >= 0 {
			inner := text[m[2]:m[3]]
			field := ""
			if i := strings.IndexByte(inner, '.'); i >= 0 {
				inner, field = inner[:i], inner[i+1:]
				if field != "username" && field != "password" {
					return nil, newErr(CodePlaceholderInvalid, "a secret placeholder field must be .username or .password")
				}
			}
			name, ok := placeholderName(inner)
			if !ok {
				return nil, newErr(CodePlaceholderInvalid, "invalid secret name in placeholder")
			}
			parts = append(parts, Part{Kind: PartSecret, Name: name, Field: field})
			continue
		}
		name, ok := placeholderName(text[m[4]:m[5]])
		if !ok {
			return nil, newErr(CodePlaceholderInvalid, "invalid secret name in placeholder")
		}
		parts = append(parts, Part{Kind: PartTOTP, Name: name})
	}
	if err := addLiteral(text[last:]); err != nil {
		return nil, err
	}
	return parts, nil
}
