package mail

import (
	"strings"
	"testing"
)

// A string in a style attribute ends at a line break, as CSS reads it. Without
// that, a quote could swallow a later "display:none" and show hidden text.
func TestHTMLStyleStringEndsAtALineBreak(t *testing.T) {
	hidden := []string{
		"<div style=\"font-family:'a\n;display:none;x:'\">SECRET</div>",
		"<div style='font-family:\"a\r;display:none;x:\"'>SECRET</div>",
		"<div style=\"font-family:'a\n/*';display:none;x:'*/;display:none\">SECRET</div>",
	}
	for _, h := range hidden {
		out, err := htmlToText(h)
		if err != nil || strings.Contains(out, "SECRET") {
			t.Errorf("shown: %q gives %q, %v", h, out, err)
		}
	}
	shown := []string{
		"<div style=\"font-family:'Helvetica Neue',\n Arial;color:#333\">VISIBLE</div>",
		"<div style=\"font-family:'a\\\nb';color:#333\">VISIBLE</div>", // an escaped line break continues the string
	}
	for _, s := range shown {
		out, err := htmlToText(s)
		if err != nil || !strings.Contains(out, "VISIBLE") {
			t.Errorf("lost: %q gives %q, %v", s, out, err)
		}
	}
}
