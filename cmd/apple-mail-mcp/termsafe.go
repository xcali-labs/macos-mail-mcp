package main

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// terminalSafe makes text from an email safe to print on a terminal, for
// both engines. It drops what a terminal would act on instead of
// show:
//   - C0 and C1 control characters and DEL, except newline and tab. ESC starts
//     OSC 52 (writes the clipboard), OSC 8 (hidden links) and CSI (moves the
//     cursor, rewrites lines); a carriage return can overwrite a line;
//   - format characters (Unicode Cf): bidi overrides and isolates, zero-width
//     characters and the like, which make text read differently from what it
//     is.
//
// Line and paragraph separators (U+2028, U+2029) become a newline. Bytes that
// are not UTF-8 become U+FFFD, so a lone C1 byte cannot reach the terminal.
func terminalSafe(s string) string {
	clean := true
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		if dropOnTerminal(r) || r == lineSep || r == paraSep || (r == utf8.RuneError && n == 1) {
			clean = false
			break
		}
		i += n
	}
	if clean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		switch {
		case r == utf8.RuneError && n == 1:
			b.WriteRune(utf8.RuneError)
		case r == lineSep || r == paraSep:
			b.WriteByte('\n')
		case dropOnTerminal(r):
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Unicode line and paragraph separators.
const (
	lineSep = rune(0x2028)
	paraSep = rune(0x2029)
)

func dropOnTerminal(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}
	return r < 0x20 || (r >= 0x7f && r <= 0x9f) || unicode.Is(unicode.Cf, r)
}

// oneLine keeps a one-line field (subject, sender, recipients, folder,
// attachment name and type) on its line: every line break, tab and line or
// paragraph separator becomes a space, so a subject cannot forge a `Link:`
// or `From:` line under it (E-5). Runs of them become one space.
func oneLine(s string) string {
	if !strings.ContainsAny(s, "\n\r\t\v\f"+string(rune(0x85))+string(lineSep)+string(paraSep)) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	gap := false
	for _, r := range s {
		switch r {
		case '\n', '\r', '\t', '\v', '\f', 0x85, lineSep, paraSep:
			if !gap {
				b.WriteByte(' ')
			}
			gap = true
			continue
		}
		gap = false
		b.WriteRune(r)
	}
	return b.String()
}

// jsonSafe escapes, in encoded JSON, what Go's encoder leaves raw and a
// terminal could act on: DEL, the C1 controls U+0080 to U+009F and format
// characters (Unicode Cf). Each becomes a \uXXXX escape (a surrogate pair
// above U+FFFF), so the JSON means the same and prints nothing hidden
// (E-6). Such characters only ever sit inside JSON strings.
func jsonSafe(b []byte) []byte {
	s := string(b)
	clean := true
	for _, r := range s {
		if jsonEscapes(r) {
			clean = false
			break
		}
	}
	if clean {
		return b
	}
	var out strings.Builder
	out.Grow(len(s) + 16)
	for _, r := range s {
		if !jsonEscapes(r) {
			out.WriteRune(r)
			continue
		}
		if r > 0xffff {
			r -= 0x10000
			fmt.Fprintf(&out, "\\u%04x\\u%04x", 0xd800+(r>>10), 0xdc00+(r&0x3ff))
			continue
		}
		fmt.Fprintf(&out, "\\u%04x", r)
	}
	return []byte(out.String())
}

func jsonEscapes(r rune) bool {
	return (r >= 0x7f && r <= 0x9f) || unicode.Is(unicode.Cf, r)
}
