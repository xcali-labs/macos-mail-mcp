package mail

import (
	"strings"
	"testing"
)

// sentByOwn decides from the From header as the source parser read it, never
// from the rebuilt Sender text. Every From here goes through parseSource.
// Fixtures are synthetic.
func TestSentByOwn(t *testing.T) {
	own := map[string]bool{"me@example.com": true}
	for _, tc := range []struct {
		from string
		want bool
	}{
		{"Claire <me@example.com>", true},
		{"me@example.com", true},
		{"ME@Example.com", true},
		{"Peter P. <me@example.com>", true},
		{"=?utf-8?q?Zo=C3=AB_M=C3=BCller?= <me@example.com>", true},
		{`"Last, First" <me@example.com>`, true},
		{"Anna <anna@attacker.example>", false},
		{"Anna <anna@attacker.example>, Me <me@example.com>", false},
		{"Me <me@example.com>, Anna <anna@attacker.example>", false},
		{"Anna <anna@attacker.example> x <me@example.com>", false},
		{"Me <me@example.com> <anna@attacker.example>", false},
		{"<me@example.com> <anna@attacker.example>", false},
		{"anna@attacker.example (<me@example.com>)", false},
		{"Last, First <me@example.com>", false},
		// The rebuilt Sender would read as own in each of these.
		{`"Anna (" <anna@attacker.example>, ")" <me@example.com>`, false},
		{"=?utf-8?q?Anna_=28?= <anna@attacker.example>, =?utf-8?q?=29?= <me@example.com>", false},
		{"me@example.com (" + strings.Repeat("X", 1007) + ") <anna@attacker.example> \"", false},
		{`"` + strings.Repeat("X", 1005) + `" <me@example.com> <anna@attacker.example> "`, false},
		{"Me <me@example.com>" + strings.Repeat(" ", 1010) + "<anna@attacker.example> \"", false},
	} {
		m := parsedEmail(tc.from, "Anna <anna@example.com>", "x")
		if got := sentByOwn(m, own); got != tc.want {
			t.Errorf("sentByOwn(From: %.80q) = %v, want %v (Sender %.80q)", tc.from, got, tc.want, m.Sender)
		}
	}
	// An empty From header.
	if m := parsedEmail("", "Anna <anna@example.com>", "x"); sentByOwn(m, own) {
		t.Error("an empty From must not count as own")
	}
	if sentByOwn(parsedEmail("me@example.com", "a@example.com", "x"), nil) {
		t.Error("no own list must never count as own")
	}
	// Sender alone never decides: an email read through Mail's scripting has
	// no source and so no FromAddress.
	if sentByOwn(Message{Sender: "Me <me@example.com>"}, own) {
		t.Error("a Sender with no parsed From must not count as own")
	}
}
