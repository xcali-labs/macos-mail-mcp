package mail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// --- helpers ---------------------------------------------------------------

// eml turns a test text into an email source: CR LF line ends.
func eml(s string) []byte { return []byte(strings.ReplaceAll(s, "\n", "\r\n")) }

const plainHead = "From: \"Banque Générale\" <info@banque.example>\nTo: me@x.example, Bob <bob@x.example>\nCc: cc@x.example\nSubject: Échéance\nMessage-ID: <abc.123@banque.example>\nDate: Tue, 17 Nov 2026 09:00:00 +0100\n"

func mustParse(t *testing.T, src []byte, truncated, partial, body bool) Message {
	t.Helper()
	m, err := parseSource(src, truncated, partial, body)
	if err != nil {
		t.Fatalf("parseSource: %v", err)
	}
	return m
}

func wantUnsupported(t *testing.T, src []byte, truncated, partial, body bool) {
	t.Helper()
	m, err := parseSource(src, truncated, partial, body)
	if !errors.Is(err, ErrSourceUnsupported) {
		t.Fatalf("got %+v, %v; want ErrSourceUnsupported", m, err)
	}
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// --- the parser ------------------------------------------------------------

func TestParseSourcePlainText(t *testing.T) {
	m := mustParse(t, eml(plainHead+"Content-Type: text/plain; charset=utf-8\n\nBonjour,\nà bientôt.\n"), false, false, true)
	if m.Subject != "Échéance" || m.Sender != "Banque Générale <info@banque.example>" {
		t.Fatalf("subject/sender: %q %q", m.Subject, m.Sender)
	}
	if fmt.Sprint(m.Recipients) != "[me@x.example bob@x.example]" || fmt.Sprint(m.CC) != "[cc@x.example]" {
		t.Fatalf("recipients: %v cc: %v", m.Recipients, m.CC)
	}
	if m.MessageIDHeader != "abc.123@banque.example" {
		t.Fatalf("message id: %q", m.MessageIDHeader)
	}
	if want := time.Date(2026, 11, 17, 8, 0, 0, 0, time.UTC); !m.Date.Equal(want) || m.Date.Location() != time.UTC {
		t.Fatalf("date: %v", m.Date)
	}
	if m.Body != "Bonjour,\nà bientôt.\n" {
		t.Fatalf("body: %q", m.Body)
	}
	if len(m.Attachments) != 0 || m.AttachmentsIncomplete {
		t.Fatalf("attachments: %+v %v", m.Attachments, m.AttachmentsIncomplete)
	}
}

// Without a Content-Type a message is plain text, as mail readers treat it.
func TestParseSourceNoContentTypeIsPlain(t *testing.T) {
	m := mustParse(t, eml("From: a@x.example\nSubject: s\n\nhello\n"), false, false, true)
	if m.Body != "hello\n" || m.Sender != "a@x.example" {
		t.Fatalf("%+v", m)
	}
}

func TestParseSourceIncludeBodyFalseSkipsTheBody(t *testing.T) {
	// The body is in a charset this tool does not read: it is never decoded.
	src := eml(plainHead + "Content-Type: text/plain; charset=koi8-r\n\nbody\n")
	m := mustParse(t, src, false, false, false)
	if m.Body != "" || m.Subject != "Échéance" {
		t.Fatalf("%+v", m)
	}
	wantUnsupported(t, src, false, false, true)
}

// 0.10.0: the plain part no longer wins. Where an alternative holds
// both, the HTML is read: it is what Mail shows.
func TestParseSourceMultipartAlternativeReadsTheHTML(t *testing.T) {
	src := eml(plainHead + `Content-Type: multipart/alternative; boundary="AA"

--AA
Content-Type: text/plain; charset=utf-8

plain text
--AA
Content-Type: text/html; charset=utf-8

<p>html text</p>
--AA--
`)
	m := mustParse(t, src, false, false, true)
	if m.Body != "html text" || len(m.Attachments) != 0 || m.AttachmentsIncomplete {
		t.Fatalf("%+v", m)
	}
}

func TestParseSourceNestedMixedWithTwoAttachments(t *testing.T) {
	pdf := "%PDF-1.4 fake pdf bytes"
	src := eml(plainHead + `Content-Type: multipart/mixed; boundary="OUT"

--OUT
Content-Type: multipart/alternative; boundary="IN"

--IN
Content-Type: text/plain; charset=utf-8
Content-Transfer-Encoding: quoted-printable

Voil=C3=A0 le texte.
--IN
Content-Type: text/html; charset=utf-8

<b>html</b>
--IN--
--OUT
Content-Type: application/pdf
Content-Disposition: attachment; filename*=utf-8''r%C3%A9sum%C3%A9.pdf
Content-Transfer-Encoding: base64

` + b64(pdf) + `
--OUT
Content-Type: application/octet-stream; name="data.csv"
Content-Disposition: attachment; filename="data.csv"
Content-Transfer-Encoding: 7bit

a,b
1,2
--OUT--
`)
	m := mustParse(t, src, false, false, true)
	if m.Body != "html" { // 0.10.0: the HTML of the alternative, not its plain part
		t.Fatalf("body: %q", m.Body)
	}
	want := []Attachment{
		{Number: 1, Name: "résumé.pdf", Type: "application/pdf", Size: int64(len(pdf))},
		// Mail's own habit: an octet-stream type is guessed from the name.
		{Number: 2, Name: "data.csv", Type: "text/csv", Size: 5},
	}
	if len(m.Attachments) != 2 || m.Attachments[0] != want[0] || m.Attachments[1].Name != want[1].Name || m.Attachments[1].Number != 2 || m.Attachments[1].Size != 8 {
		t.Fatalf("attachments: %+v", m.Attachments)
	}
	if m.AttachmentsIncomplete {
		t.Fatal("a complete message was marked incomplete")
	}
}

func TestParseSourceInlineImageIsListed(t *testing.T) {
	src := eml(plainHead + `Content-Type: multipart/related; boundary="R"

--R
Content-Type: text/html; charset=utf-8

<img src="cid:x">hello
--R
Content-Type: image/png; name="logo.png"
Content-ID: <x>
Content-Disposition: inline; filename="logo.png"
Content-Transfer-Encoding: base64

` + b64("PNGDATA") + `
--R--
`)
	m := mustParse(t, src, false, false, true)
	if m.Body != "hello" || len(m.Attachments) != 1 || m.Attachments[0].Name != "logo.png" || m.Attachments[0].Type != "image/png" || m.Attachments[0].Size != 7 {
		t.Fatalf("%+v", m)
	}
}

func TestParseSourceQuotedPrintableLatin1Body(t *testing.T) {
	m := mustParse(t, eml(plainHead+"Content-Type: text/plain; charset=ISO-8859-1\nContent-Transfer-Encoding: quoted-printable\n\ncaf=E9 =\nau lait, =A4 =80\n"), false, false, true)
	// In Latin-1 0xA4 is the currency sign and 0x80 a control character.
	if !strings.HasPrefix(m.Body, "café au lait, ¤ ") {
		t.Fatalf("body: %q", m.Body)
	}
}

func TestParseSourceLatin9EuroSign(t *testing.T) {
	m := mustParse(t, eml(plainHead+"Content-Type: text/plain; charset=iso-8859-15\nContent-Transfer-Encoding: quoted-printable\n\n=A4 5, =BC uf\n"), false, false, true)
	if m.Body != "€ 5, Œ uf\n" {
		t.Fatalf("body: %q", m.Body)
	}
}

func TestParseSourceBase64UTF8Body(t *testing.T) {
	m := mustParse(t, eml(plainHead+"Content-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: base64\n\n"+b64("Zażółć gęślą jaźń\n日本語")+"\n"), false, false, true)
	if m.Body != "Zażółć gęślą jaźń\n日本語" {
		t.Fatalf("body: %q", m.Body)
	}
}

func TestParseSourceWindows1252SmartQuotes(t *testing.T) {
	src := append(eml(plainHead+"Content-Type: text/plain; charset=windows-1252\nContent-Transfer-Encoding: 8bit\n\n"), 0x93, 'h', 'i', 0x94, ' ', 'i', 't', 0x92, 's', ' ', 0x80, '5', ' ', 0x96, ' ', 0x85)
	m := mustParse(t, src, false, false, true)
	if m.Body != "“hi” it’s €5 – …" {
		t.Fatalf("body: %q", m.Body)
	}
}

func TestParseSourceEncodedWordsInSubjectAndSender(t *testing.T) {
	src := eml("From: =?UTF-8?B?" + b64("Zoë Ångström") + "?= <zoe@x.example>\n" +
		"To: =?ISO-8859-1?Q?Andr=E9?= <andre@x.example>\n" +
		"Subject: =?windows-1252?Q?=93Quoted=94_and_?=\n =?UTF-8?B?" + b64("ünï") + "?=\n" +
		"Content-Type: text/plain\n\nx\n")
	m := mustParse(t, src, false, false, true)
	if m.Sender != "Zoë Ångström <zoe@x.example>" || fmt.Sprint(m.Recipients) != "[andre@x.example]" {
		t.Fatalf("sender: %q recipients %v", m.Sender, m.Recipients)
	}
	if m.Subject != "“Quoted” and ünï" {
		t.Fatalf("subject: %q", m.Subject)
	}
	// An encoded word in a charset this tool does not read is not passed on raw.
	wantUnsupported(t, eml("From: =?koi8-r?Q?=F0?= <a@x.example>\nSubject: s\n\nx\n"), false, false, true)
	wantUnsupported(t, eml("From: a@x.example\nSubject: =?big5?Q?=A4=A4?=\n\nx\n"), false, false, true)
}

func TestParseSourceHTMLOnly(t *testing.T) {
	src := eml(plainHead + "Content-Type: text/html; charset=utf-8\n\n" +
		"<html><head><title>T</title><style>p{color:red}</style></head><body>\n" +
		"<h1>Hello &amp; welcome</h1><p>First   paragraph,\n with a <a href=\"http://x\">link</a>.</p>" +
		"<script>alert(1)</script><ul><li>one</li><li>two&nbsp;x</li></ul><pre>  keep\n  this</pre>" +
		"<table><tr><td>a</td><td>b</td></tr></table>line<br>break</body></html>\n")
	m := mustParse(t, src, false, false, true)
	want := "Hello & welcome\n\nFirst paragraph, with a link (http://x).\n\none\ntwo x\n\n  keep\n  this\n\na b\n\nline\nbreak"
	if m.Body != want {
		t.Fatalf("body:\n%q\nwant\n%q", m.Body, want)
	}
	if strings.Contains(m.Body, "alert") || strings.Contains(m.Body, "color") || strings.Contains(m.Body, "<") {
		t.Fatalf("markup leaked: %q", m.Body)
	}
}

// 0.10.0: the HTML of an alternative wins over its plain part,
// whatever the order.
func TestParseSourceHTMLBeatsPlainWhateverTheOrder(t *testing.T) {
	src := eml(plainHead + `Content-Type: multipart/alternative; boundary="B"

--B
Content-Type: text/html

<p>html</p>
--B
Content-Type: text/plain

plain
--B--
`)
	if m := mustParse(t, src, false, false, true); m.Body != "html" {
		t.Fatalf("body: %q", m.Body)
	}
}

// A text file attached with "attachment" is a file, not the body.
func TestParseSourceAttachedTextFileIsNotTheBody(t *testing.T) {
	src := eml(plainHead + `Content-Type: multipart/mixed; boundary="B"

--B
Content-Type: text/plain; name="notes.txt"
Content-Disposition: attachment; filename="notes.txt"

the notes
--B
Content-Type: text/html

<p>the real body</p>
--B--
`)
	m := mustParse(t, src, false, false, true)
	if m.Body != "the real body" || len(m.Attachments) != 1 || m.Attachments[0].Name != "notes.txt" || m.Attachments[0].Size != 9+0 {
		t.Fatalf("%+v", m)
	}
}

func TestParseSourceUnreadableShapesAreUnsupported(t *testing.T) {
	wantUnsupported(t, eml("From: a@x.example\nContent-Type: application/pdf\n\n%PDF\n"), false, false, true)
	wantUnsupported(t, eml("From: a@x.example\nContent-Type: image/png\n\nx\n"), false, false, false)
	wantUnsupported(t, eml("From: a@x.example\nContent-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: x-uuencode\n\nx\n"), false, false, true)
	wantUnsupported(t, eml("From: a@x.example\nContent-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: base64\n\n!!!not base64!!!\n"), false, false, true)
	wantUnsupported(t, eml("From: a@x.example\nContent-Type: multipart/mixed\n\nx\n"), false, false, true)                                                                        // no boundary
	wantUnsupported(t, eml("From: a@x.example\nContent-Type: multipart/mixed; boundary=B\n\n--B\nContent-Type: image/gif\n\nx\n--B--\n"), false, false, true)                     // no text at all
	wantUnsupported(t, []byte("no headers here, just a line without a colon\r\n\r\nbody"), false, false, true)                                                                    // not a message
	wantUnsupported(t, eml("From: a@x.example\nContent-Type: multipart/mixed; boundary=B\n\n--B\nContent-Type: text/plain; charset=shift_jis\n\nx\n--B--\n"), false, false, true) // charset
	// An RFC 2231 file name in a charset Go cannot read would hide an attachment.
	wantUnsupported(t, eml("From: a@x.example\nContent-Type: multipart/mixed; boundary=B\n\n--B\nContent-Type: text/plain\n\nx\n--B\nContent-Type: application/pdf\nContent-Disposition: attachment; filename*=iso-8859-2''caf%E9.pdf\n\nx\n--B--\n"), false, false, true)
}

func nestedMultipart(levels int) []byte {
	var b strings.Builder
	b.WriteString(plainHead + "Content-Type: multipart/mixed; boundary=\"b1\"\n\n")
	for i := 1; i <= levels; i++ {
		fmt.Fprintf(&b, "--b%d\n", i)
		if i < levels {
			fmt.Fprintf(&b, "Content-Type: multipart/mixed; boundary=\"b%d\"\n\n", i+1)
		}
	}
	b.WriteString("Content-Type: text/plain\n\ndeep\n")
	for i := levels; i >= 1; i-- {
		fmt.Fprintf(&b, "--b%d--\n", i)
	}
	return eml(b.String())
}

func TestParseSourceDepthLimit(t *testing.T) {
	if m := mustParse(t, nestedMultipart(8), false, false, true); m.Body != "deep" || m.AttachmentsIncomplete {
		t.Fatalf("8 levels: %+v", m)
	}
	wantUnsupported(t, nestedMultipart(9), false, false, true)
	wantUnsupported(t, nestedMultipart(9), false, false, false) // the limit is the same without the body
}

func manyParts(n int) []byte {
	var b strings.Builder
	b.WriteString(plainHead + "Content-Type: multipart/mixed; boundary=\"B\"\n\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "--B\nContent-Type: text/plain\n\npart %d\n", i)
	}
	b.WriteString("--B--\n")
	return eml(b.String())
}

func TestParseSourcePartLimit(t *testing.T) {
	if m := mustParse(t, manyParts(200), false, false, true); m.Body != "part 0" {
		t.Fatalf("200 parts: %+v", m)
	}
	wantUnsupported(t, manyParts(201), false, false, true)
}

// --- cut, partial and unclosed ----------------------------------------------

const cutMixed = plainHead + `Content-Type: multipart/mixed; boundary="B"

--B
Content-Type: text/plain; charset=utf-8

The text is complete.
--B
Content-Type: application/pdf; name="big.pdf"
Content-Disposition: attachment; filename="big.pdf"
Content-Transfer-Encoding: base64

JVBERi0xLjQKJcfsj6IKNSAwIG9iago8PC9MZW5ndGggNiAwIFIvRmlsdGVyIC9GbGF0ZURl`

func TestParseSourceTruncatedAfterACompleteTextPart(t *testing.T) {
	m := mustParse(t, eml(cutMixed), true, false, true)
	if m.Body != "The text is complete." || !m.AttachmentsIncomplete {
		t.Fatalf("%+v", m)
	}
	// The cut attachment is listed, and its size is not guessed.
	if len(m.Attachments) != 1 || m.Attachments[0].Name != "big.pdf" || m.Attachments[0].Size != 0 {
		t.Fatalf("attachments: %+v", m.Attachments)
	}
}

func TestParseSourceTruncatedInsideTheTextPart(t *testing.T) {
	cut := plainHead + "Content-Type: multipart/mixed; boundary=\"B\"\n\n--B\nContent-Type: text/plain\n\nThe text is cut he"
	wantUnsupported(t, eml(cut), true, false, true)
	// A single-part text that was cut is the same.
	wantUnsupported(t, eml(plainHead+"Content-Type: text/plain\n\nhalf a sentence"), true, false, true)
	// Without the body nothing is asked of the text.
	if m := mustParse(t, eml(cut), true, false, false); !m.AttachmentsIncomplete || m.Body != "" {
		t.Fatalf("%+v", m)
	}
}

// An html body is not taken from a message that may be cut: the plain part
// that comes first in the whole email may be the part that is not here.
func TestParseSourceTruncatedHTMLFallbackIsUnsupported(t *testing.T) {
	cut := plainHead + "Content-Type: multipart/alternative; boundary=\"B\"\n\n--B\nContent-Type: text/html\n\n<p>html</p>\n--B\nContent-Type: text/pl"
	wantUnsupported(t, eml(cut), true, false, true)
	if m := mustParse(t, eml(strings.Replace(cut, "--B\nContent-Type: text/pl", "--B--\n", 1)), false, false, true); m.Body != "html" {
		t.Fatalf("a complete message: %+v", m)
	}
}

func TestParseSourceMissingClosingBoundary(t *testing.T) {
	// Not cut by the broker, but the last boundary line is not there.
	noClose := plainHead + "Content-Type: multipart/mixed; boundary=\"B\"\n\n--B\nContent-Type: text/plain\n\nfull text\n--B\nContent-Type: image/png; name=\"a.png\"\nContent-Disposition: attachment; filename=\"a.png\"\n\nxyz\n"
	m := mustParse(t, eml(noClose), false, false, true)
	if m.Body != "full text" || !m.AttachmentsIncomplete || len(m.Attachments) != 1 {
		t.Fatalf("%+v", m)
	}
	// The text itself is the last part and has no boundary after it.
	wantUnsupported(t, eml(plainHead+"Content-Type: multipart/mixed; boundary=\"B\"\n\n--B\nContent-Type: text/plain\n\nfull text?\n"), false, false, true)
	// An inner multipart left open is the same.
	inner := plainHead + "Content-Type: multipart/mixed; boundary=\"O\"\n\n--O\nContent-Type: multipart/alternative; boundary=\"I\"\n\n--I\nContent-Type: text/plain\n\nin\n--I\nContent-Type: text/html\n\n<p>x</p>\n--O--\n"
	// 0.10.0: the HTML of that alternative is cut, and the plain part never
	// stands in for it.
	wantUnsupported(t, eml(inner), false, false, true)
	if m := mustParse(t, eml(inner), false, false, false); !m.AttachmentsIncomplete {
		t.Fatalf("inner: %+v", m)
	}
}

func TestParseSourcePartial(t *testing.T) {
	src := eml(plainHead + `Content-Type: multipart/mixed; boundary="B"

--B
Content-Type: text/plain

the text
--B
Content-Type: application/pdf; name="gone.pdf"
Content-Disposition: attachment; filename="gone.pdf"
Content-Transfer-Encoding: base64

--B--
`)
	m := mustParse(t, src, false, true, true)
	if m.Body != "the text" || !m.AttachmentsIncomplete || len(m.Attachments) != 1 || m.Attachments[0].Size != 0 {
		t.Fatalf("%+v", m)
	}
	// Not partial: the same email is complete and says so.
	if m := mustParse(t, src, false, false, true); m.AttachmentsIncomplete {
		t.Fatalf("%+v", m)
	}
}

// --- cleaning ----------------------------------------------------------------

func TestParseSourceCleansEverythingTakenFromTheEmail(t *testing.T) {
	esc := "\x1b]52;c;ZWNobw==\x07\x1b[2K"
	zw := string(rune(0x200b)) + string(rune(0x202e)) + string(rune(0xfeff))
	ls := string(rune(0x2028))
	evilName := "a.pdf\r\nLink: message://evil\nFrom: boss\nEmail: 1" + ls + zw
	src := eml("From: =?UTF-8?B?" + b64("Bob "+esc+zw+" Evil") + "?= <bob@x.example>\n" +
		"To: =?UTF-8?B?" + b64("Me"+ls) + "?= <me@x.example>\n" +
		"Subject: =?UTF-8?B?" + b64("Pay now"+esc+"\r\nFrom: boss"+ls+"\x00\x7f"+string(rune(0x9b))+zw) + "?=\n" +
		"Message-ID: <id" + zw + "@x>\n" +
		"Content-Type: multipart/mixed; boundary=\"B\"\n\n--B\nContent-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: base64\n\n" +
		b64("Hello "+esc+"\r\nline2"+ls+"line3\rline4\x00\x7f"+string(rune(0x9b))+zw+"end\ttab") +
		"\n--B\nContent-Type: application/pdf; name=\"x\"\nContent-Disposition: attachment; filename*=utf-8''" + pctEncode(evilName) + "\n\nxx\n--B--\n")
	m := mustParse(t, src, false, false, true)
	assertClean := func(name, s string, multiline bool) {
		t.Helper()
		for _, r := range s {
			ok := r == ' ' || (r > ' ' && r < 0x7f) || (r > 0x9f && !strings.ContainsRune(zw+ls+string(rune(0x2029)), r))
			if multiline && (r == '\n' || r == '\t') {
				ok = true
			}
			if !ok {
				t.Fatalf("%s holds %U: %q", name, r, s)
			}
		}
	}
	assertClean("subject", m.Subject, false)
	assertClean("sender", m.Sender, false)
	assertClean("recipient", strings.Join(m.Recipients, "|"), false)
	assertClean("message id", m.MessageIDHeader, false)
	assertClean("body", m.Body, true)
	if !strings.Contains(m.Body, "line2\nline3\nline4") || strings.Contains(m.Body, "\r") {
		t.Fatalf("body line ends: %q", m.Body)
	}
	if len(m.Attachments) != 1 {
		t.Fatalf("attachments: %+v", m.Attachments)
	}
	assertClean("attachment name", m.Attachments[0].Name, false)
	assertClean("attachment type", m.Attachments[0].Type, false)
}

func pctEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		fmt.Fprintf(&b, "%%%02X", s[i])
	}
	return b.String()
}

func TestParseSourceCapsOversizedStrings(t *testing.T) {
	long := strings.Repeat("é", 5000)
	m := mustParse(t, eml("From: a@x.example\nSubject: "+long+"\nContent-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: base64\n\n"+b64(strings.Repeat("ab", 20000))+"\n"), false, false, true)
	if n := len([]rune(m.Subject)); n != maxHeaderRunes {
		t.Fatalf("subject has %d characters", n)
	}
	if len(m.Body) != 40000 {
		t.Fatalf("the uncut body must stay whole: %d", len(m.Body))
	}
	if cut, was := capBody(m.Body); !was || len([]rune(cut)) != maxBodyRunes {
		t.Fatalf("the cut body: %d %v", len([]rune(cut)), was)
	}
	// Bytes that are not UTF-8 in a body that says it is.
	m = mustParse(t, append(eml("From: a@x.example\nContent-Type: text/plain; charset=utf-8\n\nabc "), 0xff, 0xfe, 'x'), false, false, true)
	if m.Body != "abc ��x" {
		t.Fatalf("body: %q", m.Body)
	}
}

func TestParseSourceDatePrefersTheNewestReceivedHeader(t *testing.T) {
	both := eml("Received: from mx.example by mail.example; Wed, 18 Nov 2026 10:30:00 +0000\nReceived: from a by b; Tue, 17 Nov 2026 08:00:00 +0000\nDate: Tue, 17 Nov 2026 07:59:00 +0000\nFrom: a@x.example\n\nx\n")
	if m := mustParse(t, both, false, false, true); !m.Date.Equal(time.Date(2026, 11, 18, 10, 30, 0, 0, time.UTC)) {
		t.Fatalf("date: %v", m.Date)
	}
	// An unreadable Received header: the Date header.
	bad := eml("Received: nonsense; not a date\nDate: Tue, 17 Nov 2026 07:59:00 +0100\nFrom: a@x.example\n\nx\n")
	if m := mustParse(t, bad, false, false, true); !m.Date.Equal(time.Date(2026, 11, 17, 6, 59, 0, 0, time.UTC)) {
		t.Fatalf("date: %v", m.Date)
	}
	if m := mustParse(t, eml("From: a@x.example\n\nx\n"), false, false, true); !m.Date.IsZero() {
		t.Fatalf("no date: %v", m.Date)
	}
}

func TestCleanTextKeepsBrokerBehaviour(t *testing.T) {
	long := strings.Repeat("a", 300)
	if got := cleanBrokerText("x\x1b[0m\n" + long); len([]rune(got)) != 200 || !strings.HasPrefix(got, "x [0m ") {
		t.Fatalf("cleanBrokerText: %q", got)
	}
}

// --- Source: the checks on the answer ---------------------------------------

func sourceBroker(t *testing.T, result string) *fakeBroker {
	return newFakeBroker(t, func(c net.Conn, line []byte) {
		if strings.Contains(string(line), `"mail.mailboxes"`) {
			c.Write(okLine(fakeMailboxes))
			return
		}
		c.Write(okLine(result))
	})
}

// fakeMailboxURL is the URL fakeMailboxes lists for a mailbox id.
func fakeMailboxURL(id int64) string {
	var m struct {
		Mailboxes []struct {
			ID  int64  `json:"id"`
			URL string `json:"url"`
		} `json:"mailboxes"`
	}
	_ = json.Unmarshal([]byte(fakeMailboxes), &m)
	for _, mb := range m.Mailboxes {
		if mb.ID == id {
			return mb.URL
		}
	}
	return ""
}

// fakeSourceDate is the received date the fake broker gives every email.
const fakeSourceDate = 1793000000

// sourceWhere is the mailbox_url and date fields of a mail.source answer.
func sourceWhere(mailbox int64) string {
	return fmt.Sprintf(`"mailbox_url":%q,"date":%d,`, fakeMailboxURL(mailbox), fakeSourceDate)
}

func sourceJSON(id int64, mailbox int64, size int, truncated bool, data string) string {
	return fmt.Sprintf(`{"id":%d,"mailbox":%d,%s"read":true,"flagged":false,"partial":false,"size":%d,"truncated":%v,"data":%q}`, id, mailbox, sourceWhere(mailbox), size, truncated, data)
}

func TestSourceChecksTheAnswer(t *testing.T) {
	mib := strings.Repeat("a", brokerMaxSource)
	cases := map[string]string{
		"another id":                      sourceJSON(8, 1, 3, false, b64("abc")),
		"not base64":                      sourceJSON(7, 1, 3, false, "a b!"),
		"base64 without padding":          sourceJSON(7, 1, 2, false, "YWI"),
		"base64 with a line break":        sourceJSON(7, 1, 6, false, "YWJj\\nZGVm"),
		"base64 of the url alphabet":      sourceJSON(7, 1, 2, false, "-_8="),
		"over 1 MiB":                      sourceJSON(7, 1, brokerMaxSource+1, false, b64(mib+"b")),
		"over 1 MiB and claims cut":       sourceJSON(7, 1, brokerMaxSource+5, true, b64(mib+"b")),
		"whole but shorter than its size": sourceJSON(7, 1, 4, false, b64("abc")),
		"whole but longer than its size":  sourceJSON(7, 1, 2, false, b64("abc")),
		"cut but size is small":           sourceJSON(7, 1, 3, true, b64("abc")),
		"cut at exactly 1 MiB size":       sourceJSON(7, 1, brokerMaxSource, true, b64(mib)),
		"cut but not 1 MiB of data":       sourceJSON(7, 1, brokerMaxSource+5, true, b64("abc")),
		"cut with too long data":          sourceJSON(7, 1, brokerMaxSource+5, true, b64(mib+"b")),
		"unknown field":                   `{"id":7,"mailbox":1,"mailbox_url":"imap://ACC-1/INBOX","date":1793000000,"read":true,"flagged":false,"partial":false,"size":3,"truncated":false,"data":"YWJj","extra":1}`,
		"missing field":                   `{"id":7,"mailbox":1,"mailbox_url":"imap://ACC-1/INBOX","date":1793000000,"read":true,"flagged":false,"size":3,"truncated":false,"data":"YWJj"}`,
		"data is not a string":            `{"id":7,"mailbox":1,"mailbox_url":"imap://ACC-1/INBOX","date":1793000000,"read":true,"flagged":false,"partial":false,"size":3,"truncated":false,"data":5}`,
	}
	for name, result := range cases {
		t.Run(name, func(t *testing.T) {
			f := sourceBroker(t, result)
			_, err := f.engine(nil).Source(context.Background(), 7)
			var bad ErrBrokerBadAnswer
			if !errors.As(err, &bad) {
				t.Fatalf("got %v, want ErrBrokerBadAnswer", err)
			}
			if brokerMayFallBack(err) {
				t.Fatal("a bad answer must stand")
			}
		})
	}
	good := map[string]string{
		"whole":        sourceJSON(7, 1, 3, false, b64("abc")),
		"empty":        sourceJSON(7, 1, 0, false, ""),
		"exactly 1MiB": sourceJSON(7, 1, brokerMaxSource, false, b64(mib)),
		"cut":          sourceJSON(7, 1, brokerMaxSource+1, true, b64(mib)),
	}
	for name, result := range good {
		t.Run(name, func(t *testing.T) {
			f := sourceBroker(t, result)
			src, err := f.engine(nil).Source(context.Background(), 7)
			if err != nil || src.ID != 7 || src.Mailbox != 1 || !src.Read || src.Flagged || src.Partial {
				t.Fatalf("got %+v %v", src, err)
			}
			if reqs := f.requests(); len(reqs) != 1 || reqs[0] != `{"v":1,"verb":"mail.source","channel":"mail.apple-cli","args":{"id":7}}` {
				t.Fatalf("request: %q", reqs)
			}
		})
	}
}

// --- wiring -----------------------------------------------------------------

type sourceFixture struct {
	t       *testing.T
	f       *fakeBroker
	scripts atomic.Int32
	gate    error
	client  *Client
	sources atomic.Int32
	// lists counts mail.mailboxes calls: a read needs none.
	lists atomic.Int32
	// mailAttachments is the attachment list Mail's script answers with, and
	// runErr makes every script fail.
	mailAttachments string
	runErr          error
}

// The fake broker serves mail.mailboxes and, for mail.source, whatever source
// returns for the id. Mailbox 1 is Google:INBOX.
func newSourceFixture(t *testing.T, source func(id int64) []byte) *sourceFixture {
	x := &sourceFixture{t: t}
	x.f = newFakeBroker(t, func(c net.Conn, line []byte) {
		s := string(line)
		switch {
		case strings.Contains(s, `"mail.mailboxes"`):
			x.lists.Add(1)
			c.Write(okLine(fakeMailboxes))
		case strings.Contains(s, `"mail.source"`):
			x.sources.Add(1)
			var req struct{ Args struct{ ID int64 } }
			_ = json.Unmarshal(line, &req)
			c.Write(source(req.Args.ID))
		default:
			c.Write(refusalLine("bad_request", "unknown verb", 0))
		}
	})
	runner := &GatedRunner{
		Inner: &fakeRunner{runFunc: func(_ context.Context, script string) (string, error) {
			x.scripts.Add(1)
			if x.runErr != nil {
				return "", x.runErr
			}
			// A reply the scripting path reads: 12 fields.
			return strings.Join([]string{"7", "From Mail", "m@x.example", "r@x.example", "", "2026-11-17-3600", "Mail body", "INBOX", "true", "false", x.mailAttachments, "mid@x"}, FieldSep), nil
		}},
		Gate: gateFunc(func(context.Context) error { return x.gate }),
	}
	x.client = NewClient(runner, slog.New(slog.NewTextHandler(io.Discard, nil)))
	x.client.waitBudget = 0
	x.client.UseIndex(NewBrokerFirst(x.f.engine(nil), nil, nil), false)
	return x
}

type gateFunc func(context.Context) error

func (g gateFunc) Check(ctx context.Context) error { return g(ctx) }

func sourceAnswer(raw []byte, mailbox int64, truncated, partial bool) []byte {
	return okLine(fmt.Sprintf(`{"id":7,"mailbox":%d,%s"read":false,"flagged":true,"partial":%v,"size":%d,"truncated":%v,"data":%q}`,
		mailbox, sourceWhere(mailbox), partial, len(raw), truncated, base64.StdEncoding.EncodeToString(raw)))
}

var servedEmail = eml(plainHead + "Content-Type: text/plain; charset=utf-8\n\nFrom the broker.\n")

func TestGetMessageIsServedByTheBrokerWithoutAScript(t *testing.T) {
	x := newSourceFixture(t, func(int64) []byte { return sourceAnswer(servedEmail, 1, false, false) })
	for _, id := range []string{"7", "mref:Google:INBOX:7", " 7 "} {
		msg, err := x.client.GetMessageUncut(context.Background(), id, true)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if msg.ID != "mref:Google:INBOX:7" || msg.Mailbox != "INBOX" || msg.Read || !msg.Flagged || msg.Body != "From the broker.\n" || !msg.FromBroker || msg.Subject != "Échéance" {
			t.Fatalf("%s: %+v", id, msg)
		}
		// The date is the index's, the one a search row shows, not a header's.
		if !msg.Date.Equal(time.Unix(fakeSourceDate, 0)) || msg.Date.Location() != time.UTC {
			t.Fatalf("%s: date %v", id, msg.Date)
		}
	}
	if x.scripts.Load() != 0 {
		t.Fatalf("%d scripts ran", x.scripts.Load())
	}
	// One email is one broker call: the answer names its own mailbox.
	if x.sources.Load() != 3 || x.lists.Load() != 0 {
		t.Fatalf("%d source calls, %d mailbox lists", x.sources.Load(), x.lists.Load())
	}
	// The cut version is cut the way the scripting path cuts it.
	long := eml("From: a@x.example\nContent-Type: text/plain\n\n" + strings.Repeat("x", maxBodyRunes+10) + "\n")
	x2 := newSourceFixture(t, func(int64) []byte { return sourceAnswer(long, 1, false, false) })
	msg, err := x2.client.GetMessage(context.Background(), "7", true)
	if err != nil || !msg.BodyCut || len([]rune(msg.Body)) != maxBodyRunes {
		t.Fatalf("cut: %v cut=%v len=%d", err, msg.BodyCut, len([]rune(msg.Body)))
	}
	full, _ := x2.client.GetMessageUncut(context.Background(), "7", true)
	if full.BodyCut || len([]rune(full.Body)) <= maxBodyRunes {
		t.Fatalf("uncut: cut=%v len=%d", full.BodyCut, len([]rune(full.Body)))
	}
	// The mailbox of the email is the one the broker named.
	x3 := newSourceFixture(t, func(int64) []byte { return sourceAnswer(servedEmail, 4, false, false) })
	if msg, err := x3.client.GetMessageUncut(context.Background(), "7", false); err != nil || msg.ID != "mref:Work:INBOX:7" || msg.Body != "" {
		t.Fatalf("%+v %v", msg, err)
	}
}

func TestGetMessageViaMailNeverAsksTheBroker(t *testing.T) {
	x := newSourceFixture(t, func(int64) []byte { return sourceAnswer(servedEmail, 1, false, false) })
	msg, err := x.client.GetMessageUncutViaMail(context.Background(), "mref:Google:INBOX:7", false)
	if err != nil || msg.Subject != "From Mail" || msg.FromBroker || x.sources.Load() != 0 || x.scripts.Load() != 1 {
		t.Fatalf("%+v %v sources=%d scripts=%d", msg, err, x.sources.Load(), x.scripts.Load())
	}
}

// What the broker says stands: no script runs after any of these.
func TestGetMessageBrokerAnswersThatStandRunNoScript(t *testing.T) {
	cases := map[string]func(int64) []byte{
		"off":         func(int64) []byte { return refusalLine("off", "mail.apple-cli is off", 0) },
		"budget":      func(int64) []byte { return refusalLine("budget", "slow down", 42) },
		"internal":    func(int64) []byte { return refusalLine("internal", "boom", 0) },
		"bad_request": func(int64) []byte { return refusalLine("bad_request", "message 7 is not in the mail index", 0) },
		"broken base64": func(int64) []byte {
			return okLine(`{"id":7,"mailbox":1,"mailbox_url":"imap://ACC-1/INBOX","date":1793000000,"read":true,"flagged":false,"partial":false,"size":3,"truncated":false,"data":"@@@"}`)
		},
		"another id":      nil,
		"unreadable":      func(int64) []byte { return []byte("not json\n") },
		"unknown mailbox": func(int64) []byte { return sourceAnswer(servedEmail, 99, false, false) },
	}
	cases["another id"] = func(int64) []byte {
		return okLine(`{"id":8,"mailbox":1,"mailbox_url":"imap://ACC-1/INBOX","date":1793000000,"read":true,"flagged":false,"partial":false,"size":3,"truncated":false,"data":"YWJj"}`)
	}
	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			x := newSourceFixture(t, answer)
			_, err := x.client.GetMessageUncut(context.Background(), "mref:Google:INBOX:7", true)
			var stands errBrokerStands
			if err == nil || !errors.As(err, &stands) {
				t.Fatalf("got %v, want an answer that stands", err)
			}
			if x.scripts.Load() != 0 {
				t.Fatalf("%d scripts ran", x.scripts.Load())
			}
			switch name {
			case "off":
				var r ErrBrokerRefused
				if !errors.As(err, &r) || r.Code != "off" || !strings.Contains(err.Error(), "do not look for another way") {
					t.Fatalf("off: %v", err)
				}
			case "budget":
				var r ErrBrokerRefused
				if !errors.As(err, &r) || r.Code != "budget" || r.RetryAfter != 42*time.Second {
					t.Fatalf("budget: %v", err)
				}
			case "broken base64", "another id":
				var bad ErrBrokerBadAnswer
				if !errors.As(err, &bad) {
					t.Fatalf("%s: %v", name, err)
				}
			}
		})
	}
	// A cancelled call stands too.
	x := newSourceFixture(t, func(int64) []byte { return sourceAnswer(servedEmail, 1, false, false) })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := x.client.GetMessageUncut(ctx, "7", true); err == nil || x.scripts.Load() != 0 {
		t.Fatalf("cancelled: %v scripts=%d", err, x.scripts.Load())
	}
}

// Mail's scripting answers in the broker's place for three new named cases,
// and only through the gate.
func TestGetMessageFallsBackToOneScript(t *testing.T) {
	cases := map[string]func(int64) []byte{
		"unavailable": func(int64) []byte { return refusalLine("unavailable", "the file is not here", 0) },
		"unsupported": func(int64) []byte {
			return sourceAnswer(eml("From: a@x.example\nContent-Type: text/plain; charset=koi8-r\n\nx\n"), 1, false, false)
		},
		"not enforced": func(int64) []byte { return refusalLine("not_enforced", "no", 0) },
		"no access":    func(int64) []byte { return refusalLine("no_access", "no", 0) },
		"old broker":   func(int64) []byte { return refusalLine("bad_request", "unknown verb", 0) },
		"truncated inside the text": func(int64) []byte {
			raw := make([]byte, brokerMaxSource)
			copy(raw, eml("From: a@x.example\nContent-Type: text/plain\n\n"))
			for i := 60; i < len(raw); i++ {
				raw[i] = 'x'
			}
			return okLine(fmt.Sprintf(`{"id":7,"mailbox":1,"mailbox_url":"imap://ACC-1/INBOX","date":1793000000,"read":true,"flagged":false,"partial":false,"size":%d,"truncated":true,"data":%q}`, brokerMaxSource+10, base64.StdEncoding.EncodeToString(raw)))
		},
	}
	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			x := newSourceFixture(t, answer)
			msg, err := x.client.GetMessageUncut(context.Background(), "mref:Google:INBOX:7", true)
			if err != nil || msg.Subject != "From Mail" || msg.FromBroker {
				t.Fatalf("got %+v %v", msg, err)
			}
			if x.scripts.Load() != 1 {
				t.Fatalf("%d scripts ran, want exactly 1", x.scripts.Load())
			}
		})
	}
}

func TestGetMessageGateStillStopsTheFallback(t *testing.T) {
	for _, answer := range []func(int64) []byte{
		func(int64) []byte { return refusalLine("unavailable", "not here", 0) },
		func(int64) []byte { return refusalLine("bad_request", "unknown verb", 0) },
	} {
		x := newSourceFixture(t, answer)
		x.gate = ErrSwitchedOff{Channel: "mail.apple-cli"}
		_, err := x.client.GetMessageUncut(context.Background(), "7", true)
		if !IsGateError(err) || x.scripts.Load() != 0 {
			t.Fatalf("got %v, scripts %d", err, x.scripts.Load())
		}
		var off ErrSwitchedOff
		if !errors.As(err, &off) {
			t.Fatalf("want the gate's refusal: %v", err)
		}
	}
}

func TestGetMessageBrokerNotRunningFallsBack(t *testing.T) {
	x := newSourceFixture(t, nil)
	x.client.UseIndex(NewBrokerFirst(NewBrokerEngine("/tmp/xbt-nothing/b.sock", BrokerChannelCLI, testAccounts), nil, nil), false)
	msg, err := x.client.GetMessageUncut(context.Background(), "7", true)
	if err != nil || msg.Subject != "From Mail" || x.scripts.Load() != 1 {
		t.Fatalf("%+v %v scripts=%d", msg, err, x.scripts.Load())
	}
}

func TestOldBrokerIsAskedOnlyOnce(t *testing.T) {
	x := newSourceFixture(t, func(int64) []byte { return refusalLine("bad_request", "unknown verb", 0) })
	for i := 1; i <= 3; i++ {
		msg, err := x.client.GetMessageUncut(context.Background(), "7", true)
		if err != nil || msg.Subject != "From Mail" {
			t.Fatalf("read %d: %+v %v", i, msg, err)
		}
		if x.scripts.Load() != int32(i) {
			t.Fatalf("read %d: %d scripts", i, x.scripts.Load())
		}
	}
	if x.sources.Load() != 1 {
		t.Fatalf("the broker was asked mail.source %d times, want 1", x.sources.Load())
	}
	// Only that exact answer teaches it: another bad_request does not.
	y := newSourceFixture(t, func(int64) []byte { return refusalLine("bad_request", "message 7 is not in the mail index", 0) })
	for i := 0; i < 2; i++ {
		if _, err := y.client.GetMessageUncut(context.Background(), "7", true); err == nil {
			t.Fatal("a bad_request about the message must stand")
		}
	}
	if y.sources.Load() != 2 || y.scripts.Load() != 0 {
		t.Fatalf("asked %d times, %d scripts", y.sources.Load(), y.scripts.Load())
	}
}

// twoFiles has two attachments, a.pdf then b.png in the email's own order.
const twoFiles = plainHead + `Content-Type: multipart/mixed; boundary="B"

--B
Content-Type: text/plain

Two files attached.
--B
Content-Type: application/pdf; name="a.pdf"
Content-Disposition: attachment; filename="a.pdf"
Content-Transfer-Encoding: base64

JVBERi0=
--B
Content-Type: image/png; name="b.png"
Content-Disposition: attachment; filename="b.png"
Content-Transfer-Encoding: base64

iVBORw==
--B--
`

// Mail lists the same two files the other way round.
var mailListsTwo = strings.Join([]string{
	strings.Join([]string{"1", "b.png", "image/png", "4"}, SubSep),
	strings.Join([]string{"2", "a.pdf", "application/pdf", "5"}, SubSep),
}, ListSep)

// The attachment commands count attachments as Mail does, so a read through
// the broker takes the list from Mail: the text from the broker, the numbers
// from Mail, with one script and no body in it.
func TestBrokerReadTakesItsAttachmentNumbersFromMail(t *testing.T) {
	x := newSourceFixture(t, func(int64) []byte { return sourceAnswer(eml(twoFiles), 1, false, false) })
	x.mailAttachments = mailListsTwo
	msg, err := x.client.GetMessageUncut(context.Background(), "7", true)
	if err != nil {
		t.Fatal(err)
	}
	want := []Attachment{{Number: 1, Name: "b.png", Type: "image/png", Size: 4}, {Number: 2, Name: "a.pdf", Type: "application/pdf", Size: 5}}
	if !reflect.DeepEqual(msg.Attachments, want) || msg.AttachmentsIncomplete {
		t.Fatalf("%+v incomplete=%v", msg.Attachments, msg.AttachmentsIncomplete)
	}
	if msg.Body != "Two files attached." || msg.Subject != "Échéance" || !msg.FromBroker {
		t.Fatalf("the email itself must still be the broker's: %+v", msg)
	}
	if x.scripts.Load() != 1 || x.sources.Load() != 1 {
		t.Fatalf("%d scripts, %d source calls", x.scripts.Load(), x.sources.Load())
	}
	// A partial email: Mail's list is the whole list.
	x = newSourceFixture(t, func(int64) []byte { return sourceAnswer(eml(cutMixed), 1, false, true) })
	x.mailAttachments = mailListsTwo
	msg, err = x.client.GetMessageUncut(context.Background(), "7", true)
	if err != nil || msg.AttachmentsIncomplete || len(msg.Attachments) != 2 || msg.Body != "The text is complete." || x.scripts.Load() != 1 {
		t.Fatalf("%+v %v", msg, err)
	}
}

// When Mail cannot be asked, the attachments are named as the email names
// them, with number 0, and the email says the list is not Mail's.
func TestBrokerReadNamesAttachmentsOnlyWhenMailCannotBeAsked(t *testing.T) {
	namesOnly := func(t *testing.T, msg Message, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		want := []Attachment{{Number: 0, Name: "a.pdf", Type: "application/pdf", Size: 5}, {Number: 0, Name: "b.png", Type: "image/png", Size: 4}}
		if !reflect.DeepEqual(msg.Attachments, want) || !msg.AttachmentsIncomplete || msg.Body != "Two files attached." {
			t.Fatalf("%+v incomplete=%v body=%q", msg.Attachments, msg.AttachmentsIncomplete, msg.Body)
		}
	}
	serve := func(int64) []byte { return sourceAnswer(eml(twoFiles), 1, false, false) }

	// The XCOM gate says no to the script (the switch went off in between).
	x := newSourceFixture(t, serve)
	x.gate = ErrSwitchedOff{Channel: BrokerChannelCLI}
	msg, err := x.client.GetMessageUncut(context.Background(), "7", true)
	namesOnly(t, msg, err)
	if x.scripts.Load() != 0 {
		t.Fatalf("%d scripts ran past the gate", x.scripts.Load())
	}

	// Mail does not answer.
	x = newSourceFixture(t, serve)
	x.runErr = errors.New("Mail is not there")
	msg, err = x.client.GetMessageUncut(context.Background(), "7", true)
	namesOnly(t, msg, err)

	// A run that may not drive Mail at all: no script is even tried.
	x = newSourceFixture(t, serve)
	x.client.runner = &GatedRunner{Inner: NoScriptRunner{}, Gate: gateFunc(func(context.Context) error { return nil })}
	msg, err = x.client.GetMessageUncut(context.Background(), "7", true)
	namesOnly(t, msg, err)
	if x.scripts.Load() != 0 {
		t.Fatalf("%d scripts ran", x.scripts.Load())
	}
	// Such a run still reads an email with no attachment, and says plainly
	// what it cannot do.
	x = newSourceFixture(t, func(int64) []byte { return sourceAnswer(servedEmail, 1, false, false) })
	x.client.runner = NoScriptRunner{}
	if msg, err := x.client.GetMessageUncut(context.Background(), "7", true); err != nil || msg.Body != "From the broker.\n" {
		t.Fatalf("%+v %v", msg, err)
	}
	if _, err := x.client.GetMessageUncutViaMail(context.Background(), "mref:Google:INBOX:7", false); !errors.Is(err, ErrNoScripts) {
		t.Fatalf("want ErrNoScripts, got %v", err)
	}
}

// With no date in the index the email's own headers date it.
func TestBrokerReadFallsBackToTheHeadersForTheDate(t *testing.T) {
	raw := eml("From: a@x.example\nDate: Mon, 16 Nov 2026 13:11:00 +0000\nContent-Type: text/plain\n\nhi\n")
	x := newSourceFixture(t, func(int64) []byte {
		return okLine(fmt.Sprintf(`{"id":7,"mailbox":1,"mailbox_url":"imap://ACC-1/INBOX","date":0,"read":true,"flagged":false,"partial":false,"size":%d,"truncated":false,"data":%q}`,
			len(raw), base64.StdEncoding.EncodeToString(raw)))
	})
	msg, err := x.client.GetMessageUncut(context.Background(), "7", true)
	if err != nil || !msg.Date.Equal(time.Date(2026, 11, 16, 13, 11, 0, 0, time.UTC)) {
		t.Fatalf("%v %v", msg.Date, err)
	}
}

// The mailbox comes from the URL in the answer. A URL of an account Mail no
// longer has, or one that is no mailbox URL, is an error that stands.
func TestBrokerReadNamesTheMailboxFromTheAnswer(t *testing.T) {
	for _, url := range []string{"imap://GONE/INBOX", "", "nonsense"} {
		raw := servedEmail
		x := newSourceFixture(t, func(int64) []byte {
			return okLine(fmt.Sprintf(`{"id":7,"mailbox":1,"mailbox_url":%q,"date":1,"read":true,"flagged":false,"partial":false,"size":%d,"truncated":false,"data":%q}`,
				url, len(raw), base64.StdEncoding.EncodeToString(raw)))
		})
		_, err := x.client.GetMessageUncut(context.Background(), "7", true)
		var stands errBrokerStands
		if err == nil || !errors.As(err, &stands) || x.scripts.Load() != 0 {
			t.Fatalf("%q: %v, %d scripts", url, err, x.scripts.Load())
		}
	}
}

// A BrokerFirst keeps the named list: the new errors are on it, a plain error
// is not.
func TestBrokerMayFallBackNamesTheNewCases(t *testing.T) {
	for name, err := range map[string]error{
		"not here":    fmt.Errorf("%w (x)", ErrSourceNotHere),
		"unsupported": unsupported("x"),
		"old broker":  fmt.Errorf("%w (x)", ErrBrokerNoSource),
	} {
		if !brokerMayFallBack(err) {
			t.Errorf("%s may not fall back", name)
		}
	}
	for name, err := range map[string]error{
		"plain": errors.New("boom"), "off": ErrBrokerRefused{Code: "off"}, "unavailable": ErrBrokerRefused{Code: "unavailable"},
		"bad request": ErrBrokerRefused{Code: "bad_request", Message: "unknown verb"}, "bad answer": ErrBrokerBadAnswer{"x"},
	} {
		if brokerMayFallBack(err) {
			t.Errorf("%s may fall back", name)
		}
	}
}

// --- flags-only searches -------------------------------------------------------

func TestFlagsOnlySearchRules(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	old := brokerNow
	brokerNow = func() time.Time { return now }
	defer func() { brokerNow = old }()
	at := func(d time.Duration) *time.Time { t := now.Add(-d); return &t }
	day := 24 * time.Hour

	f := newFakeBroker(t, serveVerbs)
	e := f.engine(nil)
	ctx := context.Background()

	allowed := map[string]SearchQuery{
		"unread, 7 days":        {UnreadOnly: true, DateFrom: at(7 * day)},
		"read only":             {ReadOnly: true, DateFrom: at(7 * day)},
		"flagged":               {FlaggedOnly: true, DateFrom: at(1 * day)},
		"has attachment":        {HasAttachment: true, DateFrom: at(30 * day)},
		"31 days to now":        {UnreadOnly: true, DateFrom: at(31 * day)},
		"31 days with an end":   {UnreadOnly: true, DateFrom: at(40 * day), DateTo: at(9 * day)},
		"zero-length window":    {UnreadOnly: true, DateFrom: at(0), DateTo: at(0)},
		"two flags":             {UnreadOnly: true, FlaggedOnly: true, HasAttachment: true, DateFrom: at(2 * day)},
		"with text no dates":    {SubjectContains: "lunch", UnreadOnly: true},
		"with text old window":  {SubjectContains: "lunch", DateFrom: at(400 * day)},
		"with words long range": {Words: []string{"lunch"}, DateFrom: at(900 * day), DateTo: at(1 * day)},
	}
	for name, q := range allowed {
		if err := brokerCannotSearch(q, 20, 0); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	refused := map[string]SearchQuery{
		"32 days to now":         {UnreadOnly: true, DateFrom: at(31*day + time.Second)},
		"32 days with an end":    {UnreadOnly: true, DateFrom: at(50 * day), DateTo: at(18*day - time.Second)},
		"a year":                 {FlaggedOnly: true, DateFrom: at(365 * day)},
		"end before start":       {UnreadOnly: true, DateFrom: at(1 * day), DateTo: at(2 * day)},
		"start in the future":    {UnreadOnly: true, DateFrom: at(-1 * day)}, // end is now: before the start
		"no start date":          {UnreadOnly: true},
		"only an end date":       {UnreadOnly: true, DateTo: at(1 * day)},
		"no flag":                {DateFrom: at(1 * day)},
		"no flag with end":       {DateFrom: at(5 * day), DateTo: at(1 * day)},
		"account is not a flag":  {Account: "Google", DateFrom: at(1 * day)},
		"nothing":                {},
		"flag, window too large": {HasAttachment: true, ReadOnly: true, DateFrom: at(100 * day)},
	}
	for name, q := range refused {
		var c ErrBrokerCannot
		if err := brokerCannotSearch(q, 20, 0); !errors.As(err, &c) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A refused one never reaches the broker.
	before := f.conns.Load()
	for _, q := range refused {
		var c ErrBrokerCannot
		if _, err := e.Search(ctx, q); !errors.As(err, &c) {
			t.Fatalf("search: %v", err)
		}
	}
	if f.conns.Load() != before {
		t.Fatalf("%d connections for refused searches", f.conns.Load()-before)
	}
}

func TestFlagsOnlySearchSendsBothDates(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	old := brokerNow
	calls := 0
	brokerNow = func() time.Time { calls++; return now }
	defer func() { brokerNow = old }()
	from := now.Add(-31 * 24 * time.Hour)

	f := newFakeBroker(t, serveVerbs)
	e := f.engine(nil)
	if _, err := e.Search(context.Background(), SearchQuery{UnreadOnly: true, DateFrom: &from, Limit: 5}); err != nil {
		t.Fatal(err)
	}
	reqs := f.requests()
	last := reqs[len(reqs)-1]
	want := fmt.Sprintf(`"unread_only":true,"date_from":%d,"date_to":%d,"limit":5,"offset":0}}`, from.Unix(), now.Unix())
	if !strings.Contains(last, want) {
		t.Fatalf("request:\n%s\nwant it to contain %s", last, want)
	}
	if calls != 1 {
		t.Fatalf("the clock was read %d times; the window that is checked must be the one that is sent", calls)
	}
	// An end date the caller gave is sent as it is; a text search with no end sends none.
	to := now.Add(-24 * time.Hour)
	if _, err := e.Search(context.Background(), SearchQuery{FlaggedOnly: true, DateFrom: &from, DateTo: &to, Limit: 5}); err != nil {
		t.Fatal(err)
	}
	reqs = f.requests()
	if !strings.Contains(reqs[len(reqs)-1], fmt.Sprintf(`"date_from":%d,"date_to":%d`, from.Unix(), to.Unix())) {
		t.Fatalf("request: %s", reqs[len(reqs)-1])
	}
	if _, err := e.Search(context.Background(), SearchQuery{SubjectContains: "lunch", DateFrom: &from, Limit: 5}); err != nil {
		t.Fatal(err)
	}
	reqs = f.requests()
	if strings.Contains(reqs[len(reqs)-1], "date_to") {
		t.Fatalf("a text search got an end date it did not ask for: %s", reqs[len(reqs)-1])
	}
}

// An older broker answers bad_request to such a search. That answer stands,
// and no script runs.
func TestFlagsOnlySearchRefusedByAnOldBrokerStands(t *testing.T) {
	f := newFakeBroker(t, func(c net.Conn, line []byte) {
		if strings.Contains(string(line), `"mail.mailboxes"`) {
			c.Write(okLine(fakeMailboxes))
			return
		}
		c.Write(refusalLine("bad_request", "the search needs a text filter", 0))
	})
	var scripts atomic.Int32
	c := NewClient(&fakeRunner{runFunc: func(context.Context, string) (string, error) { scripts.Add(1); return "", nil }}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.UseIndex(NewBrokerFirst(f.engine(nil), nil, nil), false)
	from := time.Now().Add(-48 * time.Hour)
	_, err := c.SearchMessages(context.Background(), SearchQuery{UnreadOnly: true, DateFrom: &from, Limit: 5})
	var stands errBrokerStands
	var r ErrBrokerRefused
	if !errors.As(err, &stands) || !errors.As(err, &r) || r.Code != "bad_request" || scripts.Load() != 0 {
		t.Fatalf("got %v, scripts %d", err, scripts.Load())
	}
}

// The broker installed before 0.9.0 refuses a search with no text filter with
// exactly this answer. That is the same as refusing before sending: Mail's
// scripting answers through the gate, and the broker is not asked again.
func TestOldBrokerNoTextAnswerIsCannotAndRemembered(t *testing.T) {
	const oldMsg = "a search needs a text filter: subject, sender, to, cc, filename or words"
	var searches atomic.Int32
	f := newFakeBroker(t, func(c net.Conn, line []byte) {
		s := string(line)
		switch {
		case strings.Contains(s, `"mail.mailboxes"`):
			c.Write(okLine(fakeMailboxes))
		case strings.Contains(s, `"mail.search"`):
			searches.Add(1)
			if strings.Contains(s, `"subject"`) {
				c.Write(refusalLine("bad_request", "some other problem", 0))
				return
			}
			c.Write(refusalLine("bad_request", oldMsg, 0))
		}
	})
	var scripts atomic.Int32
	var gateAsked atomic.Int32
	runner := &GatedRunner{
		Inner: &fakeRunner{runFunc: func(context.Context, string) (string, error) {
			scripts.Add(1)
			return "META" + FieldSep + "5" + FieldSep + "5" + FieldSep + "false", nil
		}},
		Gate: gateFunc(func(context.Context) error { gateAsked.Add(1); return nil }),
	}
	c := NewClient(runner, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.waitBudget = 0
	e := f.engine(nil)
	c.UseIndex(NewBrokerFirst(e, nil, nil), false)
	from := time.Now().Add(-48 * time.Hour)
	q := SearchQuery{Account: "Google", UnreadOnly: true, DateFrom: &from, Limit: 5}

	res, err := c.SearchMessages(context.Background(), q)
	if err != nil || res.Engine != "mail" || scripts.Load() == 0 || gateAsked.Load() == 0 {
		t.Fatalf("first: %+v %v scripts=%d gate=%d", res, err, scripts.Load(), gateAsked.Load())
	}
	if searches.Load() != 1 {
		t.Fatalf("the broker saw %d searches, want 1", searches.Load())
	}
	// Directly: the answer is ErrBrokerCannot.
	var cn ErrBrokerCannot
	if _, err := e.Search(context.Background(), q); !errors.As(err, &cn) {
		t.Fatalf("got %v", err)
	}
	// The second search with no text filter never reaches the broker (not even for mailboxes).
	conns := f.conns.Load()
	scriptsBefore := scripts.Load()
	if res, err := c.SearchMessages(context.Background(), q); err != nil || res.Engine != "mail" || scripts.Load() == scriptsBefore {
		t.Fatalf("second: %+v %v", res, err)
	}
	if searches.Load() != 1 || f.conns.Load() != conns {
		t.Fatalf("the broker was asked again: searches=%d connections +%d", searches.Load(), f.conns.Load()-conns)
	}
	// A search with text still goes to the broker, and another bad_request stands.
	var scriptsNow = scripts.Load()
	_, err = c.SearchMessages(context.Background(), SearchQuery{Account: "Google", SubjectContains: "lunch", Limit: 5})
	var stands errBrokerStands
	if !errors.As(err, &stands) || scripts.Load() != scriptsNow || searches.Load() != 2 {
		t.Fatalf("text search: %v scripts %d searches %d", err, scripts.Load(), searches.Load())
	}
}

// A bad_request that is not exactly the old answer, on a search with no text
// filter, stands and is not remembered.
func TestOtherBadRequestOnAFlagsOnlySearchStands(t *testing.T) {
	var searches atomic.Int32
	f := newFakeBroker(t, func(c net.Conn, line []byte) {
		if strings.Contains(string(line), `"mail.mailboxes"`) {
			c.Write(okLine(fakeMailboxes))
			return
		}
		searches.Add(1)
		c.Write(refusalLine("bad_request", "a search needs a text filter: subject, sender, to, cc, filename or words.", 0))
	})
	e := f.engine(nil)
	from := time.Now().Add(-48 * time.Hour)
	for i := 1; i <= 2; i++ {
		_, err := e.Search(context.Background(), SearchQuery{UnreadOnly: true, DateFrom: &from, Limit: 5})
		var r ErrBrokerRefused
		if !errors.As(err, &r) || r.Code != "bad_request" || brokerMayFallBack(err) {
			t.Fatalf("got %v", err)
		}
		if searches.Load() != int32(i) {
			t.Fatalf("searches %d, want %d", searches.Load(), i)
		}
	}
}
