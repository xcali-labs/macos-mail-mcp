package mail

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	netmail "net/mail"
	"net/textproto"
	"strings"
	"time"
	"unicode/utf8"
)

// This file turns the stored source of one email (RFC 822 bytes, as XCOM
// Broker's mail.source gives them) into the Message the scripting path gives.
// The bytes come from outside, so every string that leaves here has been
// through cleanText (the cleaning of cleanBrokerText), and every limit is
// checked before anything is built.

const (
	// maxHeaderRunes caps every one-line field taken from an email (the broker
	// itself cuts its text fields at 1024 bytes).
	maxHeaderRunes = 1024
	// maxSourceBodyRunes caps an uncut body. A 1 MiB source cannot reach it
	// except by decoding to more characters than bytes.
	maxSourceBodyRunes = 1 << 20
	// maxSourceDepth is how many multipart levels deep a message may go, the
	// outermost multipart being level 1.
	maxSourceDepth = 8
	// maxSourceParts is how many parts of multipart messages one email may have
	// in all.
	maxSourceParts = 200
	// maxSourceRecipients caps To and Cc read from a source.
	maxSourceRecipients = 200
	// maxLinkRunes cuts the address of a link in the text.
	maxLinkRunes = 500
)

func unsupported(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrSourceUnsupported, fmt.Sprintf(format, a...))
}

// --- charsets (no module: the five this tool reads) ------------------------

// win1252High maps the bytes 0x80 to 0x9F of windows-1252. The five bytes the
// charset leaves undefined map to the C1 control of the same value, as the
// Go and WHATWG tables do; cleanText turns those into spaces.
var win1252High = [32]rune{
	0x20AC, 0x0081, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021,
	0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0x008D, 0x017D, 0x008F,
	0x0090, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
	0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0x009D, 0x017E, 0x0178,
}

// latin9Diff is what iso-8859-15 puts in place of eight iso-8859-1 characters.
var latin9Diff = map[byte]rune{
	0xA4: 0x20AC, 0xA6: 0x0160, 0xA8: 0x0161, 0xB4: 0x017D,
	0xB8: 0x017E, 0xBC: 0x0152, 0xBD: 0x0153, 0xBE: 0x0178,
}

// decodeCharset turns b, in the named charset, into UTF-8 text. A charset
// other than the five this tool reads is ErrSourceUnsupported. UTF-8 that is
// not valid is passed on; cleanText turns the bad bytes into U+FFFD.
func decodeCharset(label string, b []byte) (string, error) {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "utf-8", "utf8":
		return string(b), nil
	case "us-ascii", "ascii":
		return string(b), nil // a byte above 127 is bad UTF-8: U+FFFD later
	case "iso-8859-1", "latin1":
		r := make([]rune, len(b))
		for i, c := range b {
			r[i] = rune(c)
		}
		return string(r), nil
	case "iso-8859-15", "latin-9", "latin9":
		r := make([]rune, len(b))
		for i, c := range b {
			if d, ok := latin9Diff[c]; ok {
				r[i] = d
			} else {
				r[i] = rune(c)
			}
		}
		return string(r), nil
	case "windows-1252", "cp1252":
		r := make([]rune, len(b))
		for i, c := range b {
			if c >= 0x80 && c <= 0x9F {
				r[i] = win1252High[c-0x80]
			} else {
				r[i] = rune(c)
			}
		}
		return string(r), nil
	}
	return "", unsupported("the charset %q is not one this tool reads", label)
}

// headerDecoder reads RFC 2047 encoded words. utf-8, us-ascii and iso-8859-1
// are built into mime.WordDecoder; the rest come from decodeCharset.
var headerDecoder = &mime.WordDecoder{CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
	b, err := io.ReadAll(io.LimitReader(input, brokerMaxSource))
	if err != nil {
		return nil, err
	}
	s, err := decodeCharset(charset, b)
	if err != nil {
		return nil, err
	}
	return strings.NewReader(s), nil
}}

// decodeHeaderText decodes the encoded words of one header value. An encoded
// word in a charset this tool does not read is ErrSourceUnsupported.
func decodeHeaderText(s string) (string, error) {
	if !strings.Contains(s, "=?") {
		return s, nil
	}
	d, err := headerDecoder.DecodeHeader(s)
	if err != nil {
		if errors.Is(err, ErrSourceUnsupported) {
			return "", err
		}
		return "", unsupported("a header could not be decoded")
	}
	return d, nil
}

// --- headers ---------------------------------------------------------------

// addressList reads an address header. Each result is the address alone
// (addrs) and the form the scripting path gives for a sender (shown): the name
// and then the address in angle brackets, or the address when there is no name.
func addressList(raw string) (addrs, shown []string, err error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil, nil
	}
	if _, err := decodeHeaderText(raw); err != nil {
		return nil, nil, err // an unknown charset must not pass as "unparsed"
	}
	p := netmail.AddressParser{WordDecoder: headerDecoder}
	list, perr := p.ParseList(raw)
	if perr != nil {
		// A header this tool cannot split into addresses is kept as text.
		text, _ := decodeHeaderText(raw)
		for _, part := range strings.Split(text, ",") {
			if part = cleanText(part, maxHeaderRunes, false); part != "" {
				addrs = append(addrs, part)
				shown = append(shown, part)
			}
		}
		return addrs, shown, nil
	}
	for _, a := range list {
		addr := cleanText(a.Address, maxHeaderRunes, false)
		if addr == "" {
			continue
		}
		addrs = append(addrs, addr)
		if name := cleanText(a.Name, maxHeaderRunes, false); name != "" {
			shown = append(shown, name+" <"+addr+">")
		} else {
			shown = append(shown, addr)
		}
	}
	return addrs, shown, nil
}

// singleFromAddress is the one address of a From header, in lower case, as
// the address parser reads the raw header: "" unless the whole header parses
// and gives exactly one mailbox. It works on the header itself, never on the
// text Sender is rebuilt into (names unquoted, encoded words decoded, cut at a
// length), so a name cannot hide a second address and a cut cannot drop one.
// An address cleanText would change (a control character, past the length
// cap) gives "" too.
func singleFromAddress(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	p := netmail.AddressParser{WordDecoder: headerDecoder}
	list, err := p.ParseList(raw)
	if err != nil || len(list) != 1 {
		return ""
	}
	addr := list[0].Address
	if addr == "" || cleanText(addr, maxHeaderRunes, false) != addr {
		return ""
	}
	return strings.ToLower(addr)
}

// sourceDate gives the date the email reached the mailbox as closely as the
// source tells it. The scripting path uses Mail's "date received", which the
// source does not carry. The newest Received header (the first one, added by
// the last server before the mailbox) is that date as the server saw it, so it
// is used first; the Date header, which the sender writes, is the fallback.
func sourceDate(h netmail.Header) time.Time {
	if rec := h["Received"]; len(rec) > 0 {
		if i := strings.LastIndex(rec[0], ";"); i >= 0 {
			if t, err := netmail.ParseDate(strings.TrimSpace(rec[0][i+1:])); err == nil {
				return t.UTC()
			}
		}
	}
	if t, err := h.Date(); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

// --- the walk --------------------------------------------------------------

// srcPart is one leaf part of the message, still encoded.
type srcPart struct {
	ctype    string
	params   map[string]string
	disp     string
	name     string // the file name, decoded, not yet cleaned
	encoding string
	raw      []byte
	whole    bool // the part's own end was seen (the boundary after it, or the end of the source)
	parent   int  // index in srcWalk.boxes of the multipart it sits in, or -1
}

// srcBox is one multipart of the message.
type srcBox struct {
	ctype  string
	parent int  // the multipart it sits in, or -1
	closed bool // its closing boundary was seen
}

type srcWalk struct {
	parts     []srcPart
	boxes     []srcBox
	truncated bool // the broker cut the source: no closing boundary can be trusted
	count     int  // parts of multiparts seen
	allClosed bool // every multipart ended with its closing boundary
}

// inside says whether box b is box a or sits somewhere within it.
func (w *srcWalk) inside(b, a int) bool {
	for ; b >= 0; b = w.boxes[b].parent {
		if b == a {
			return true
		}
	}
	return false
}

func (w *srcWalk) walk(h textproto.MIMEHeader, body io.Reader, level int, whole bool, parent int) error {
	ctype, params := mediaType(h.Get("Content-Type"))
	if strings.HasPrefix(ctype, "multipart/") {
		if level > maxSourceDepth {
			return unsupported("more than %d multipart levels", maxSourceDepth)
		}
		boundary := params["boundary"]
		if boundary == "" {
			return unsupported("a multipart part has no boundary")
		}
		me := len(w.boxes)
		w.boxes = append(w.boxes, srcBox{ctype: ctype, parent: parent})
		mr := multipart.NewReader(body, boundary)
		for {
			p, err := mr.NextRawPart()
			if err == io.EOF {
				w.boxes[me].closed = true
				return nil // the closing boundary
			}
			if err != nil {
				w.allClosed = false
				return nil // ends without its closing boundary; what was read stands
			}
			if w.count++; w.count > maxSourceParts {
				return unsupported("more than %d parts", maxSourceParts)
			}
			if err := w.walk(p.Header, p, level+1, true, me); err != nil {
				return err
			}
		}
	}
	raw, err := io.ReadAll(body)
	part := srcPart{
		ctype: ctype, params: params, raw: raw,
		encoding: strings.ToLower(strings.TrimSpace(h.Get("Content-Transfer-Encoding"))),
		whole:    whole && err == nil,
		parent:   parent,
	}
	var dparams map[string]string
	part.disp, dparams, _ = mime.ParseMediaType(h.Get("Content-Disposition"))
	part.disp = strings.ToLower(part.disp)
	name := dparams["filename"]
	if name == "" {
		name = params["name"]
	}
	if name == "" {
		// Go drops an RFC 2231 name in a charset other than UTF-8 and ASCII.
		// That would hide an attachment, so it is not guessed at.
		for _, k := range []string{"Content-Disposition", "Content-Type"} {
			if v := strings.ToLower(h.Get(k)); strings.Contains(v, "name*") {
				return unsupported("a file name this tool cannot decode")
			}
		}
	}
	if name != "" {
		if name, err = decodeHeaderText(name); err != nil {
			return err
		}
	}
	part.name = name
	w.parts = append(w.parts, part)
	return nil
}

// decodeTransfer undoes the Content-Transfer-Encoding of a part.
func (p srcPart) decodeTransfer() ([]byte, error) {
	switch p.encoding {
	case "", "7bit", "8bit", "binary", "quoted-printable", "base64":
	default:
		return nil, unsupported("the transfer encoding %q is not one this tool reads", p.encoding)
	}
	data, err := mimeAttachment{encoding: p.encoding, raw: p.raw}.decode()
	if err != nil {
		return nil, unsupported("a part could not be decoded")
	}
	return data, nil
}

// text gives the text of a text/plain or text/html part as UTF-8.
func (p srcPart) text() (string, error) {
	data, err := p.decodeTransfer()
	if err != nil {
		return "", err
	}
	if cs := p.params["charset"]; strings.TrimSpace(cs) != "" {
		return decodeCharset(cs, data)
	}
	if utf8.Valid(data) {
		return string(data), nil
	}
	return decodeCharset("windows-1252", data) // no charset and not UTF-8: what mailers mean
}

// --- the parser ------------------------------------------------------------

// parseSource reads one email's source into a Message. It sets everything the
// source tells: Subject, Sender, Recipients, CC, Date, Body, Attachments,
// MessageIDHeader and AttachmentsIncomplete. The caller sets ID, Mailbox, Read
// and Flagged, which the index knows and the source does not.
//
// truncated and partial come from the broker: the source is cut at 1 MiB, or
// Mail kept the email without its attachments (a `.partial.emlx` file). The
// text is accepted when the part it comes from is complete; otherwise the
// answer is ErrSourceUnsupported and the caller reads the email another way.
func parseSource(data []byte, truncated, partial, includeBody bool) (Message, error) {
	msg, err := netmail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return Message{}, unsupported("the headers could not be read")
	}
	var out Message

	subject, err := decodeHeaderText(msg.Header.Get("Subject"))
	if err != nil {
		return Message{}, err
	}
	out.Subject = cleanText(subject, maxHeaderRunes, false)
	_, from, err := addressList(msg.Header.Get("From"))
	if err != nil {
		return Message{}, err
	}
	out.Sender = cleanText(strings.Join(from, ", "), maxHeaderRunes*2, false)
	out.FromAddress = singleFromAddress(msg.Header.Get("From"))
	if out.Recipients, _, err = addressList(msg.Header.Get("To")); err != nil {
		return Message{}, err
	}
	if out.CC, _, err = addressList(msg.Header.Get("Cc")); err != nil {
		return Message{}, err
	}
	if len(out.Recipients) > maxSourceRecipients {
		out.Recipients = out.Recipients[:maxSourceRecipients]
	}
	if len(out.CC) > maxSourceRecipients {
		out.CC = out.CC[:maxSourceRecipients]
	}
	out.Date = sourceDate(msg.Header)
	out.MessageIDHeader = cleanText(strings.Trim(strings.TrimSpace(msg.Header.Get("Message-Id")), "<>"), maxHeaderRunes, false)
	out.Bulk = strings.TrimSpace(msg.Header.Get("List-Unsubscribe")) != "" || strings.TrimSpace(msg.Header.Get("List-Id")) != ""

	w := srcWalk{allClosed: true, truncated: truncated}
	h := textproto.MIMEHeader(msg.Header)
	if root, _ := mediaType(h.Get("Content-Type")); !strings.HasPrefix(root, "multipart/") && !strings.HasPrefix(root, "text/") {
		return Message{}, unsupported("the email is neither multipart nor text")
	}
	if err := w.walk(h, msg.Body, 1, !truncated, -1); err != nil {
		return Message{}, err
	}
	// The structure is cut when the source is, or a multipart has no closing
	// boundary: what is not seen may hold anything.
	cut := truncated || !w.allClosed
	out.AttachmentsIncomplete = cut || partial

	// The body: the first text/plain that is not an attachment, else the first
	// text/html. But where a multipart/alternative holds a plain and an HTML
	// version, the HTML is read: it is what Mail shows, and the plain version
	// can say something else. A cut message gives an html body only
	// if it is not cut: a plain part that was not seen would have come first.
	chosen := -1
	for i, p := range w.parts {
		if p.ctype == "text/plain" && p.disp != "attachment" {
			chosen = i
			break
		}
	}
	var siblings map[int]bool // the plain versions of the chosen HTML: not attachments
	if chosen >= 0 {
		if alt := w.alternativeOf(w.parts[chosen].parent); alt >= 0 {
			if h := w.firstHTMLIn(alt); h >= 0 {
				siblings = map[int]bool{}
				for i, p := range w.parts {
					if i != h && w.inside(p.parent, alt) && p.ctype == "text/plain" && p.disp != "attachment" {
						siblings[i] = true
					}
				}
				chosen = h
			} else if (!w.boxes[alt].closed || w.truncated) && includeBody {
				// The alternative is cut: its HTML may be in the part that was
				// not seen, so the plain one must not stand in for it.
				return Message{}, unsupported("the email is cut before its HTML version")
			}
		}
	}
	if chosen < 0 && !cut {
		for i, p := range w.parts {
			if p.ctype == "text/html" && p.disp != "attachment" {
				chosen = i
				break
			}
		}
	}
	if includeBody {
		if chosen < 0 {
			return Message{}, unsupported("no text part could be used")
		}
		p := w.parts[chosen]
		if !p.whole {
			return Message{}, unsupported("the text of this email is cut")
		}
		text, err := p.text()
		if err != nil {
			return Message{}, err // an HTML that cannot be read never falls back to the plain version
		}
		if p.ctype == "text/html" {
			if text, err = htmlToText(text); err != nil {
				return Message{}, err // never the plain version, never a half-read text
			}
		}
		out.Body = cleanText(text, maxSourceBodyRunes, true)
	}

	// Attachments: every leaf that is not the body and not its plain version,
	// named or not, by the rules of isAttachmentPart (the ones the attachment
	// commands use, so the list resembles Mail's): an attachment disposition
	// with no name, a forwarded message, an inline PDF or picture. A part with
	// no name gets the name it would be saved under. They come in the email's
	// own order.
	for i, p := range w.parts {
		if i == chosen || siblings[i] {
			continue
		}
		name := displayName(cleanText(p.name, maxHeaderRunes, false))
		if !isAttachmentPart(p.ctype, p.disp, name) {
			continue
		}
		ctype := cleanText(p.ctype, 255, false)
		number := len(out.Attachments) + 1
		if name == "" {
			name = safeFileName("", number, ctype)
		}
		att := Attachment{Number: number, Name: name, Type: typeOrGuess(ctype, name)}
		if p.whole && !partial {
			if b, err := p.decodeTransfer(); err == nil {
				att.Size = int64(len(b))
			}
		}
		out.Attachments = append(out.Attachments, att)
	}
	return out, nil
}

// alternativeOf is the nearest multipart/alternative that holds box b (b
// itself counts), or -1.
func (w *srcWalk) alternativeOf(b int) int {
	for ; b >= 0; b = w.boxes[b].parent {
		if w.boxes[b].ctype == "multipart/alternative" {
			return b
		}
	}
	return -1
}

// firstHTMLIn is the first text/html leaf that is not an attachment within box
// alt, also when it sits in a multipart/related inside it, or -1.
func (w *srcWalk) firstHTMLIn(alt int) int {
	for i, p := range w.parts {
		if p.ctype == "text/html" && p.disp != "attachment" && w.inside(p.parent, alt) {
			return i
		}
	}
	return -1
}

// --- html to text ----------------------------------------------------------
