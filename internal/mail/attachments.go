package mail

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	netmail "net/mail"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Attachments are read from the message's raw source, which Mail hands over
// through scripting. Nothing is written by Mail and no Full Disk Access is
// needed. Text comes from macOS's own converters (PDFKit, textutil), fed on
// stdin, so reading never writes a file either.

const (
	maxSourceBytes     = 120 << 20 // the raw message, base64 included
	maxAttachmentBytes = 50 << 20
	maxMIMEDepth       = 8
	maxMIMEParts       = 400
	maxFileNameBytes   = 200
)

var (
	ErrAttachmentTooLarge = errors.New("attachment_too_large: this attachment is larger than 50 MB. Tell the user to open it in Apple Mail")
	ErrNotDownloaded      = errors.New("attachment_not_downloaded: Apple Mail has not downloaded this attachment yet. Tell the user to open the email in Apple Mail once, then ask again")
	errAttachmentMissing  = errors.New("attachment_not_readable: this attachment could not be found inside the email. Tell the user to open it in Apple Mail")
	errAttachmentDamaged  = errors.New("attachment_damaged: this attachment is damaged and cannot be read. Tell the user to open it in Apple Mail")
)

// fetchedAttachment is one attachment's bytes, with the name and type Mail
// shows for it.
type fetchedAttachment struct {
	ref    messageRef
	number int
	name   string
	ctype  string
	data   []byte
}

func (c *Client) fetchAttachment(ctx context.Context, messageID string, number int) (fetchedAttachment, error) {
	if number < 1 {
		return fetchedAttachment{}, errors.New("number must be 1 or more: use the number from the attachments list of get_message")
	}
	ref, err := decodeMessageRef(messageID)
	if err != nil {
		return fetchedAttachment{}, err
	}
	raw, err := c.runScript(ctx, buildAttachmentScript(ref.NumericID, ref.Account, ref.Mailbox, number))
	if err != nil {
		if n, ok := attachmentCountFromError(err); ok {
			if n == 0 {
				return fetchedAttachment{}, errors.New("this email has no attachments")
			}
			return fetchedAttachment{}, fmt.Errorf("this email has %d attachments: use a number from 1 to %d", n, n)
		}
		return fetchedAttachment{}, err
	}
	f := strings.SplitN(raw, FieldSep, 6)
	if len(f) != 6 {
		return fetchedAttachment{}, errors.New("unexpected attachment payload format")
	}
	count, _ := strconv.Atoi(strings.TrimSpace(f[0]))
	mailName := displayName(f[1])
	mailType := strings.ToLower(strings.TrimSpace(f[2]))
	downloaded := !strings.EqualFold(strings.TrimSpace(f[3]), "false")
	sameBefore, _ := strconv.Atoi(strings.TrimSpace(f[4]))
	source := f[5]
	if len(source) > maxSourceBytes {
		return fetchedAttachment{}, ErrAttachmentTooLarge
	}

	part, ok := pickPart(parseMIMEAttachments(source), mailName, sameBefore, number, count)
	if !ok {
		if !downloaded {
			return fetchedAttachment{}, ErrNotDownloaded
		}
		return fetchedAttachment{}, errAttachmentMissing
	}
	data, err := part.decode()
	if err != nil {
		return fetchedAttachment{}, err
	}
	name := mailName
	if name == "" {
		name = part.name
	}
	ctype := mailType
	if ctype == "" || ctype == "application/octet-stream" {
		if part.ctype != "" {
			ctype = part.ctype
		}
	}
	return fetchedAttachment{ref: ref, number: number, name: name, ctype: ctype, data: data}, nil
}

// ReadAttachment returns one window of an attachment's text, starting at
// character start. The whole text of the last attachment read is kept, so
// reading on through a long one asks Mail only once.
func (c *Client) ReadAttachment(ctx context.Context, messageID string, number, start int) (AttachmentText, error) {
	if start < 0 {
		return AttachmentText{}, errors.New("start must be 0 or more")
	}
	full, err := c.AttachmentFullText(ctx, messageID, number)
	if err != nil {
		return AttachmentText{}, err
	}
	return textWindow(full, start)
}

// AttachmentFullText returns an attachment's whole text (up to 8 MB), for
// the CLI. TotalChars is set; NextStart is 0.
func (c *Client) AttachmentFullText(ctx context.Context, messageID string, number int) (AttachmentText, error) {
	full, ok := c.attCache.get(messageID, number)
	if ok {
		// The kept text came from Mail: the XCOM gate is asked again before
		// it is served, and a no empties the cache (G-2).
		if err := c.allowed(ctx); err != nil {
			c.attCache.clear()
			return AttachmentText{}, err
		}
	}
	if !ok {
		att, err := c.fetchAttachment(ctx, messageID, number)
		if err != nil {
			return AttachmentText{}, err
		}
		full = c.extractText(ctx, att.name, att.ctype, att.data)
		full.Name, full.Type = att.name, att.ctype
		full.TotalChars = len([]rune(full.Text))
		c.attCache.put(messageID, number, full)
	}
	return full, nil
}

// AttachmentBytes returns an attachment's raw bytes with its name and type.
func (c *Client) AttachmentBytes(ctx context.Context, messageID string, number int) (name, ctype string, data []byte, err error) {
	att, err := c.fetchAttachment(ctx, messageID, number)
	if err != nil {
		return "", "", nil, err
	}
	return att.name, att.ctype, att.data, nil
}

func textWindow(full AttachmentText, start int) (AttachmentText, error) {
	r := []rune(full.Text)
	if start > len(r) {
		return AttachmentText{}, fmt.Errorf("start is past the end: this attachment has %d characters", len(r))
	}
	end := start + maxBodyRunes
	if end > len(r) {
		end = len(r)
	}
	out := full
	out.Text = string(r[start:end])
	out.Start = start
	out.TotalChars = len(r)
	out.NextStart = 0
	if end < len(r) {
		out.NextStart = end
	}
	return out, nil
}

// SaveAttachment writes one attachment into the save folder under a cleaned
// version of its name. It never replaces a file: a taken name gets a number.
// The file is marked as downloaded from the internet, as Mail itself does, so
// macOS checks it before anything in it can run.
func (c *Client) SaveAttachment(ctx context.Context, messageID string, number int) (SavedAttachment, error) {
	if c.save.Default == "" {
		return SavedAttachment{}, errors.New("saving attachments is not set up on this computer")
	}
	return c.SaveAttachmentTo(ctx, messageID, number, c.save.Default)
}

// SaveAttachmentTo is SaveAttachment into a save folder (see SaveFolders) or
// a folder inside one, with the same rules. The folder must exist. Any other
// folder is refused before Mail is asked.
func (c *Client) SaveAttachmentTo(ctx context.Context, messageID string, number int, dir string) (SavedAttachment, error) {
	folder, err := c.openSaveFolder(dir)
	if err != nil {
		return SavedAttachment{}, err
	}
	defer folder.Close()
	att, err := c.fetchAttachment(ctx, messageID, number)
	if err != nil {
		return SavedAttachment{}, err
	}

	base := safeFileName(att.name, att.number, att.ctype)
	var name string
	var file *os.File
	for i := 1; i <= 99; i++ {
		name = numberedName(base, i)
		// O_EXCL also refuses a symlink planted under this name.
		file, err = folder.create(name)
		if err == nil || !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	if err != nil {
		return SavedAttachment{}, errors.New("nothing was saved: no free file name in the folder")
	}
	_, werr := file.Write(att.data)
	cerr := file.Close()
	if werr != nil || cerr != nil {
		_ = folder.remove(name)
		return SavedAttachment{}, errors.New("nothing was saved: the file could not be written")
	}
	path := filepath.Join(folder.real, name)
	if err := c.quarantine(ctx, path); err != nil {
		_ = folder.remove(name)
		c.logger.Warn("quarantine failed, file removed", slog.String("error", err.Error()))
		return SavedAttachment{}, errors.New("nothing was saved: the file could not be marked as downloaded")
	}
	c.audit("save_attachment", map[string]any{"message": att.ref.NumericID, "mailbox": att.ref.Mailbox, "folder": folder.real, "file": name, "bytes": len(att.data)})
	return SavedAttachment{Path: path, Name: name, Type: att.ctype, Size: len(att.data)}, nil
}

// quarantineWithXattr sets the flag browsers and Mail put on downloads.
func (c *Client) quarantineWithXattr(ctx context.Context, path string) error {
	value := fmt.Sprintf("0081;%08x;apple-mail-mcp;", time.Now().Unix())
	_, err := c.commands.Run(ctx, nil, "/usr/bin/xattr", "-w", "com.apple.quarantine", value, path)
	return err
}

// attachmentCache keeps the full text of the last attachment read.
type attachmentCache struct {
	mu   sync.Mutex
	key  string
	text AttachmentText
}

func (a *attachmentCache) get(messageID string, number int) (AttachmentText, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := messageID + "#" + strconv.Itoa(number)
	if a.key == "" || a.key != key {
		return AttachmentText{}, false
	}
	return a.text, true
}

func (a *attachmentCache) clear() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.key, a.text = "", AttachmentText{}
}

func (a *attachmentCache) put(messageID string, number int, text AttachmentText) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.key = messageID + "#" + strconv.Itoa(number)
	a.text = text
}

// parseAttachmentList reads get_message's attachment field. Each row carries
// its own number, so a damaged row drops out without renumbering the rest.
func parseAttachmentList(raw string) []Attachment {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []Attachment
	for _, row := range strings.Split(raw, ListSep) {
		f := strings.Split(row, SubSep)
		if len(f) != 4 {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(f[0]))
		if err != nil || n < 1 {
			continue
		}
		size, _ := strconv.ParseFloat(strings.TrimSpace(f[3]), 64)
		// Name and type come from Mail and from an outsider: one clean line each.
		name := cleanMailName(f[1])
		out = append(out, Attachment{Number: n, Name: name, Type: typeOrGuess(cleanText(f[2], 255, false), name), Size: int64(size)})
	}
	return out
}

// typeOrGuess keeps Mail's type, or guesses it from the extension: Mail on
// macOS 27 returns an empty MIME type for every attachment.
func typeOrGuess(mailType, name string) string {
	t := strings.ToLower(strings.TrimSpace(mailType))
	if t != "" && t != "application/octet-stream" {
		return t
	}
	if guess := mime.TypeByExtension(strings.ToLower(filepath.Ext(name))); guess != "" {
		guess, _, _ = strings.Cut(guess, ";")
		return strings.TrimSpace(guess)
	}
	return t
}

func attachmentCountFromError(err error) (int, bool) {
	const marker = "attachment_not_found:"
	text := err.Error()
	i := strings.Index(text, marker)
	if i < 0 {
		return 0, false
	}
	rest := text[i+len(marker):]
	j := 0
	for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
		j++
	}
	n, convErr := strconv.Atoi(rest[:j])
	return n, convErr == nil
}

// mimeAttachment is one attachment part of a message, still encoded.
type mimeAttachment struct {
	name     string
	ctype    string
	encoding string
	raw      []byte
}

// parseMIMEAttachments lists the parts of a raw message that are attachments,
// in the order they appear. A malformed message gives what could be read.
func parseMIMEAttachments(source string) []mimeAttachment {
	msg, err := netmail.ReadMessage(strings.NewReader(source))
	if err != nil {
		return nil
	}
	var out []mimeAttachment
	walkMIME(textproto.MIMEHeader(msg.Header), msg.Body, 0, &out)
	return out
}

func walkMIME(h textproto.MIMEHeader, body io.Reader, depth int, out *[]mimeAttachment) {
	if depth > maxMIMEDepth || len(*out) >= maxMIMEParts {
		return
	}
	ctype, params := mediaType(h.Get("Content-Type"))
	if strings.HasPrefix(ctype, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return
		}
		mr := multipart.NewReader(body, boundary)
		for len(*out) < maxMIMEParts {
			p, err := mr.NextRawPart()
			if err != nil {
				return
			}
			walkMIME(p.Header, p, depth+1, out)
		}
		return
	}
	disp, dparams, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	name := dparams["filename"]
	if name == "" {
		name = params["name"]
	}
	name = displayName(decodeWords(name))
	if !isAttachmentPart(ctype, strings.ToLower(disp), name) {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxSourceBytes))
	if err != nil {
		return
	}
	*out = append(*out, mimeAttachment{name: name, ctype: ctype, encoding: strings.ToLower(strings.TrimSpace(h.Get("Content-Transfer-Encoding"))), raw: raw})
}

// mediaType parses a Content-Type, treating a missing or broken one as plain
// text, as mail readers do.
func mediaType(header string) (string, map[string]string) {
	ctype, params, err := mime.ParseMediaType(header)
	if ctype == "" || (err != nil && !errors.Is(err, mime.ErrInvalidMediaParameter)) {
		return "text/plain", nil
	}
	return strings.ToLower(ctype), params
}

var signatureTypes = map[string]bool{
	"application/pkcs7-signature":   true,
	"application/x-pkcs7-signature": true,
	"application/pgp-signature":     true,
	"application/pgp-encrypted":     true,
}

// isAttachmentPart says whether a leaf part is an attachment rather than the
// message text or a signature.
func isAttachmentPart(ctype, disp, name string) bool {
	switch {
	case signatureTypes[ctype]:
		return false
	case disp == "attachment", name != "", ctype == "message/rfc822":
		return true
	case strings.HasPrefix(ctype, "text/"):
		return false
	}
	return true // a nameless picture or file outside the text
}

// pickPart finds Mail's attachment number among the parsed parts: by name
// first (the sameBefore-th part with that name), then by position when both
// lists have the same length.
func pickPart(parts []mimeAttachment, mailName string, sameBefore, number, mailCount int) (mimeAttachment, bool) {
	if key := nameKey(mailName); key != "" {
		seen := 0
		for _, p := range parts {
			if nameKey(p.name) == key {
				if seen == sameBefore {
					return p, true
				}
				seen++
			}
		}
	}
	if len(parts) == mailCount && number >= 1 && number <= len(parts) {
		return parts[number-1], true
	}
	return mimeAttachment{}, false
}

func nameKey(s string) string {
	return foldText(strings.TrimSpace(displayName(s)))
}

// decode undoes the transfer encoding. Base64 is read leniently: mailers
// wrap it with spaces and sometimes drop the padding.
func (p mimeAttachment) decode() ([]byte, error) {
	var data []byte
	switch p.encoding {
	case "base64":
		clean := make([]byte, 0, len(p.raw))
		for _, b := range p.raw {
			if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
				clean = append(clean, b)
			}
		}
		clean = bytes.TrimRight(clean, "=")
		data = make([]byte, base64.RawStdEncoding.DecodedLen(len(clean)))
		n, err := base64.RawStdEncoding.Decode(data, clean)
		if err != nil {
			return nil, errAttachmentDamaged
		}
		data = data[:n]
	case "quoted-printable":
		var err error
		data, err = io.ReadAll(io.LimitReader(quotedprintable.NewReader(bytes.NewReader(p.raw)), maxAttachmentBytes+1))
		if err != nil {
			return nil, errAttachmentDamaged
		}
	default:
		data = p.raw
	}
	if len(data) > maxAttachmentBytes {
		return nil, ErrAttachmentTooLarge
	}
	return data, nil
}

var wordDecoder = new(mime.WordDecoder)

// decodeWords decodes =?charset?...?= words (UTF-8 and Latin-1). Anything it
// cannot decode is kept as it is.
func decodeWords(s string) string {
	if !strings.Contains(s, "=?") {
		return s
	}
	if d, err := wordDecoder.DecodeHeader(s); err == nil {
		return d
	}
	return s
}

// displayName drops control and invisible formatting characters (including
// the right-to-left override that disguises "fdp.exe" as "exe.pdf").
func displayName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == utf8.RuneError || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Cc, r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// instructionFileNames are names coding agents read as instructions when
// they find them in a folder they work in. An attachment never lands under
// one of them as it is.
var instructionFileNames = map[string]bool{
	"claude.md":               true,
	"claude.local.md":         true,
	"agents.md":               true,
	"agents.override.md":      true,
	"gemini.md":               true,
	"skill.md":                true,
	"copilot-instructions.md": true,
}

// safeFileName makes an outsider's attachment name safe as one file name:
// no folder parts, no hidden-file dot, no invisible characters, not too
// long, and not a name agents read as instructions.
func safeFileName(name string, number int, ctype string) string {
	var b strings.Builder
	for _, r := range displayName(name) {
		switch r {
		case '/', '\\', ':':
			b.WriteRune('-')
		default:
			b.WriteRune(r)
		}
	}
	s := strings.Trim(b.String(), " . ")
	if s == "" {
		s = fmt.Sprintf("attachment %d%s", number, extensionFor(ctype))
	}
	if instructionFileNames[strings.ToLower(s)] {
		s = "attachment " + s
	}
	if len(s) > maxFileNameBytes {
		ext := filepath.Ext(s)
		if len(ext) > 16 {
			ext = ""
		}
		stem := s[:len(s)-len(ext)]
		cut := maxFileNameBytes - len(ext)
		if cut > len(stem) {
			cut = len(stem)
		}
		for cut > 0 && !utf8.RuneStart(stem[cut]) {
			cut--
		}
		s = strings.TrimRight(stem[:cut], " .") + ext
	}
	return s
}

func numberedName(base string, i int) string {
	if i <= 1 {
		return base
	}
	ext := filepath.Ext(base)
	return fmt.Sprintf("%s %d%s", strings.TrimSuffix(base, ext), i, ext)
}

func extensionFor(ctype string) string {
	switch ctype {
	case "application/pdf":
		return ".pdf"
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/heic":
		return ".heic"
	case "text/plain":
		return ".txt"
	case "text/html":
		return ".html"
	case "text/calendar":
		return ".ics"
	case "message/rfc822":
		return ".eml"
	}
	return ""
}
