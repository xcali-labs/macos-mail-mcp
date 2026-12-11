package mail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	netmail "net/mail"
	"net/textproto"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// CommandRunner runs one of macOS's own tools with stdin, by absolute path,
// with no shell. Tests replace it.
type CommandRunner interface {
	Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)
}

const (
	converterTimeout = 60 * time.Second
	maxTextBytes     = 8 << 20
)

type execCommandRunner struct{}

func (execCommandRunner) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, converterTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	out, err := cmd.Output()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("%s timed out after %s", filepath.Base(name), converterTimeout)
	}
	if err != nil {
		return nil, fmt.Errorf("%s failed: %w", filepath.Base(name), err)
	}
	return out, nil
}

// pdfScript reads a PDF from stdin with macOS's PDFKit and returns
// "OK:<pages>:<text>", "ERR:open" or "ERR:locked".
const pdfScript = `ObjC.import("PDFKit");
function run(argv) {
	var data = $.NSFileHandle.fileHandleWithStandardInput.readDataToEndOfFile;
	var doc = $.PDFDocument.alloc.initWithData(data);
	if (doc.isNil()) return "ERR:open";
	if (doc.isLocked) return "ERR:locked";
	var text = doc.string;
	return "OK:" + doc.pageCount + ":" + (text.isNil() ? "" : text.js);
}`

// Attachment kinds. The readable ones have text; the others say what the
// file is, so the model can tell the user.
const (
	kindPDF          = "pdf"
	kindDocument     = "document"
	kindText         = "text"
	kindEmail        = "email"
	kindPicture      = "picture"
	kindSpreadsheet  = "spreadsheet"
	kindPresentation = "presentation"
	kindArchive      = "archive"
	kindAudio        = "audio"
	kindVideo        = "video"
	kindOther        = "file"
)

// textutilFormats maps a file extension to textutil's -format name.
var textutilFormats = map[string]string{
	".doc": "doc", ".docx": "docx", ".rtf": "rtf", ".odt": "odt",
	".html": "html", ".htm": "html", ".webarchive": "webarchive", ".wordml": "wordml",
}

var textutilTypes = map[string]string{
	"application/msword": "doc",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": "docx",
	"application/rtf": "rtf",
	"text/rtf":        "rtf",
	"application/vnd.oasis.opendocument.text": "odt",
	"text/html": "html",
}

var textExtensions = map[string]bool{
	".txt": true, ".csv": true, ".tsv": true, ".md": true, ".ics": true,
	".vcf": true, ".json": true, ".xml": true, ".log": true,
}

var textTypes = map[string]bool{
	"application/json": true, "application/xml": true, "application/ics": true,
	"application/csv": true, "application/x-csv": true,
}

var unreadableExtensions = map[string]string{
	".jpg": kindPicture, ".jpeg": kindPicture, ".png": kindPicture, ".gif": kindPicture, ".heic": kindPicture,
	".tif": kindPicture, ".tiff": kindPicture, ".bmp": kindPicture, ".webp": kindPicture,
	".xlsx": kindSpreadsheet, ".xls": kindSpreadsheet, ".numbers": kindSpreadsheet, ".ods": kindSpreadsheet,
	".pptx": kindPresentation, ".ppt": kindPresentation, ".key": kindPresentation, ".odp": kindPresentation,
	".zip": kindArchive, ".rar": kindArchive, ".7z": kindArchive, ".gz": kindArchive, ".tar": kindArchive,
}

// classifyAttachment decides how to read an attachment. The extension wins
// over the declared type, because senders often label a PDF as
// application/octet-stream.
func classifyAttachment(name, ctype string, data []byte) (kind, format string) {
	ext := strings.ToLower(filepath.Ext(name))
	switch {
	case ctype == "message/rfc822" || ext == ".eml":
		return kindEmail, ""
	case ext == ".pdf" || ctype == "application/pdf" || bytes.HasPrefix(data, []byte("%PDF-")):
		return kindPDF, ""
	case textutilFormats[ext] != "":
		return kindDocument, textutilFormats[ext]
	case textExtensions[ext]:
		return kindText, ""
	case unreadableExtensions[ext] != "":
		return unreadableExtensions[ext], ""
	case textutilTypes[ctype] != "":
		return kindDocument, textutilTypes[ctype]
	case strings.HasPrefix(ctype, "text/") || textTypes[ctype]:
		return kindText, ""
	case strings.HasPrefix(ctype, "image/"):
		return kindPicture, ""
	case strings.HasPrefix(ctype, "audio/"):
		return kindAudio, ""
	case strings.HasPrefix(ctype, "video/"):
		return kindVideo, ""
	case strings.Contains(ctype, "spreadsheet") || strings.Contains(ctype, "excel"):
		return kindSpreadsheet, ""
	case strings.Contains(ctype, "presentation") || strings.Contains(ctype, "powerpoint"):
		return kindPresentation, ""
	case strings.Contains(ctype, "zip") || strings.Contains(ctype, "compressed"):
		return kindArchive, ""
	}
	return kindOther, ""
}

// extractText turns an attachment into plain text, or says why it cannot.
// Converter failures become a reason, not an error, so the model can explain.
func (c *Client) extractText(ctx context.Context, name, ctype string, data []byte) AttachmentText {
	kind, format := classifyAttachment(name, ctype, data)
	res := AttachmentText{Kind: kind}
	switch kind {
	case kindPDF:
		res.Text, res.Pages, res.Unreadable = c.pdfText(ctx, data)
	case kindDocument:
		text, err := c.textutil(ctx, data, format)
		if err != nil {
			c.logger.Warn("textutil failed", slog.String("format", format), slog.String("error", err.Error()))
			res.Unreadable = "damaged"
		}
		res.Text = text
	case kindText:
		res.Text = decodeText(data)
	case kindEmail:
		res.Text = c.emailText(ctx, data)
	default:
		res.Unreadable = kind
	}
	res.Text = tidyText(res.Text)
	if res.Unreadable == "" && strings.TrimSpace(res.Text) == "" {
		res.Unreadable = "empty"
		if kind == kindPDF {
			res.Unreadable = "scan"
		}
	}
	return res
}

func (c *Client) pdfText(ctx context.Context, data []byte) (text string, pages int, unreadable string) {
	out, err := c.commands.Run(ctx, data, "/usr/bin/osascript", "-l", "JavaScript", "-e", pdfScript)
	if err != nil {
		c.logger.Warn("pdf read failed", slog.String("error", err.Error()))
		return "", 0, "damaged"
	}
	s := strings.TrimRight(string(out), "\r\n")
	switch {
	case strings.HasPrefix(s, "ERR:locked"):
		return "", 0, "locked"
	case strings.HasPrefix(s, "OK:"):
		rest := s[len("OK:"):]
		i := strings.Index(rest, ":")
		if i < 0 {
			return "", 0, "damaged"
		}
		pages, _ = strconv.Atoi(rest[:i])
		return rest[i+1:], pages, ""
	}
	return "", 0, "damaged"
}

func (c *Client) textutil(ctx context.Context, data []byte, format string) (string, error) {
	out, err := c.commands.Run(ctx, data, "/usr/bin/textutil", "-stdin", "-stdout", "-format", format, "-convert", "txt", "-encoding", "UTF-8")
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// emailText gives an attached email's main headers and its text.
func (c *Client) emailText(ctx context.Context, data []byte) string {
	msg, err := netmail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return decodeText(data)
	}
	var b strings.Builder
	for _, k := range []string{"From", "To", "Cc", "Date", "Subject"} {
		if v := msg.Header.Get(k); v != "" {
			fmt.Fprintf(&b, "%s: %s\n", k, displayName(decodeWords(v)))
		}
	}
	b.WriteString("\n")
	var plain, html []byte
	findBodies(textproto.MIMEHeader(msg.Header), msg.Body, 0, &plain, &html)
	switch {
	case plain != nil:
		b.WriteString(decodeText(plain))
	case html != nil:
		if text, err := c.textutil(ctx, html, "html"); err == nil {
			b.WriteString(text)
		}
	}
	return b.String()
}

// findBodies finds the first plain-text and first HTML body of a message,
// skipping its attachments.
func findBodies(h textproto.MIMEHeader, body io.Reader, depth int, plain, html *[]byte) {
	if depth > maxMIMEDepth || *plain != nil {
		return
	}
	ctype, params := mediaType(h.Get("Content-Type"))
	if strings.HasPrefix(ctype, "multipart/") {
		if params["boundary"] == "" {
			return
		}
		mr := multipart.NewReader(body, params["boundary"])
		for *plain == nil {
			p, err := mr.NextRawPart()
			if err != nil {
				return
			}
			findBodies(p.Header, p, depth+1, plain, html)
		}
		return
	}
	disp, _, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	if strings.EqualFold(disp, "attachment") || (ctype != "text/plain" && ctype != "text/html") {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxSourceBytes))
	if err != nil {
		return
	}
	data, err := mimeAttachment{encoding: strings.ToLower(strings.TrimSpace(h.Get("Content-Transfer-Encoding"))), raw: raw}.decode()
	if err != nil {
		return
	}
	if ctype == "text/plain" && *plain == nil {
		*plain = data
	} else if ctype == "text/html" && *html == nil {
		*html = data
	}
}

// decodeText reads UTF-8 (with or without a byte-order mark) and UTF-16 with
// a mark; anything else is read as Latin-1, which never fails.
func decodeText(b []byte) string {
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	if len(b) >= 2 && ((b[0] == 0xff && b[1] == 0xfe) || (b[0] == 0xfe && b[1] == 0xff)) {
		little := b[0] == 0xff
		b = b[2:]
		u := make([]uint16, 0, len(b)/2)
		for i := 0; i+1 < len(b); i += 2 {
			if little {
				u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
			} else {
				u = append(u, uint16(b[i])<<8|uint16(b[i+1]))
			}
		}
		return string(utf16.Decode(u))
	}
	if utf8.Valid(b) {
		return string(b)
	}
	r := make([]rune, len(b))
	for i, x := range b {
		r[i] = rune(x)
	}
	return string(r)
}

// tidyText normalises line ends, drops control characters other than tab and
// newline, and caps the size.
func tidyText(s string) string {
	if len(s) > maxTextBytes {
		cut := maxTextBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\r', r == '\f', r == '\v', r == 0x2028, r == 0x2029:
			b.WriteByte('\n')
		case r == '\n', r == '\t':
			b.WriteRune(r)
		case r < 0x20, r == 0x7f, r == utf8.RuneError:
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}
