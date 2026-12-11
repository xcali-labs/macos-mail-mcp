package mail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
)

// This file is the client of the XCOM Broker: a small program that may hold
// Full Disk Access, so that this tool does not need it. The broker answers a
// few fixed, read-only questions about Mail's index over a Unix socket in the
// user's home folder. The wire format and the limits below are copied from
// xcom_core::broker and from docs/BROKER.md of the XCOM repo.
//
// What this client does NOT do: it does not prove who is on the other end of
// the socket. It checks that the socket and its folder belong to the person
// running this tool (see checkBrokerSocket). Another process of the same
// person could still listen there and fake the broker. That is not
// authentication and nothing here pretends it is.

const (
	// brokerProtocol is the `v` of every request.
	brokerProtocol = 1
	// BrokerSocketDir is the socket folder below the home folder (SOCKET_DIR).
	BrokerSocketDir = "Library/Application Support/ai.xcali.xcom.broker"
	// BrokerSocketName is the socket file in that folder (SOCKET_NAME).
	BrokerSocketName = "broker.sock"
	// brokerMaxRequest is the largest request line the broker reads (MAX_REQUEST).
	brokerMaxRequest = 64 * 1024
	// brokerMaxReply is the largest reply line a client reads (MAX_REPLY).
	brokerMaxReply = 8 << 20
	// brokerCallTimeout is how long one whole call may take (CALL_TIMEOUT).
	brokerCallTimeout = 10 * time.Second
	// brokerConnectTimeout is how long connecting may take.
	brokerConnectTimeout = time.Second
	// brokerProbeTimeout is how long the doctor's health check waits (PROBE_TIMEOUT).
	brokerProbeTimeout = time.Second

	// The channels of this tool. The broker checks the switch of the
	// channel a request names.
	BrokerChannelCLI = "mail.apple-cli"
	BrokerChannelMCP = "mail.apple-mcp"
)

// The broker's limits for a search (crates/xcom-broker/src/mail.rs).
const (
	brokerMaxMailboxes = 2000
	brokerMaxText      = 200 // bytes, each text filter
	brokerMaxWords     = 8
	brokerMaxWord      = 100 // bytes
	brokerMaxLimit     = 50  // rows per call
	brokerMaxOffset    = 450
	brokerMaxThread    = 100 // rows of one conversation

	// brokerMaxSource is the most bytes of one email mail.source returns.
	brokerMaxSource = 1 << 20
	// brokerFlagsOnlyDays is the longest date window of a search with no text
	// filter (Security ruling, question 12).
	brokerFlagsOnlyDays = 31
)

// brokerNow is the clock a flags-only search uses for an open end date.
var brokerNow = time.Now

// ErrBrokerNotRunning means nothing usable answers at the broker's socket:
// there is no socket, it is not ours, or nobody accepts a connection.
var ErrBrokerNotRunning = errors.New("XCOM Broker is not running")

// ErrBrokerBadAnswer means the broker took the call but did not answer in a
// way this tool accepts: too slow, cut off, too long or not what it should be.
type ErrBrokerBadAnswer struct{ Detail string }

func (e ErrBrokerBadAnswer) Error() string {
	return "XCOM Broker did not answer properly: " + e.Detail
}

// ErrBrokerRefused is the broker saying no. Code is one of bad_request, off,
// not_enforced, budget, no_access, unavailable or internal. RetryAfter is set
// on a budget refusal. This client never waits for it.
type ErrBrokerRefused struct {
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (e ErrBrokerRefused) Error() string {
	s := fmt.Sprintf("XCOM Broker refused (%s): %s", e.Code, e.Message)
	if e.RetryAfter > 0 {
		s += fmt.Sprintf(" Try again in %d s.", int(e.RetryAfter/time.Second))
	}
	return s
}

// ErrBrokerCannot means the broker's rules do not allow this search or this
// page, so it was not even sent. The caller should use another engine.
type ErrBrokerCannot struct{ Reason string }

func (e ErrBrokerCannot) Error() string {
	return "XCOM Broker cannot serve this: " + e.Reason
}

func cannot(format string, a ...any) error {
	return ErrBrokerCannot{Reason: fmt.Sprintf(format, a...)}
}

// The three answers of mail.source that let Mail's scripting read the email
// instead (see brokerMayFallBack). Nothing else about the broker's answer to
// this verb ever does.
var (
	// ErrSourceNotHere: the gate passed, but the email's file is not on this
	// Mac where expected, or it has an unexpected layout (`unavailable`).
	ErrSourceNotHere = errors.New("the stored source of this email is not on this Mac")
	// ErrSourceUnsupported: the broker gave the email, but this tool could not
	// read it (a charset, an encoding or a layout it does not handle).
	ErrSourceUnsupported = errors.New("this tool cannot read the stored source of this email")
	// ErrBrokerNoSource: an older broker that does not know mail.source.
	ErrBrokerNoSource = errors.New("this XCOM Broker is too old to give an email's source")
)

var brokerCodes = map[string]bool{
	"bad_request": true, "off": true, "not_enforced": true, "budget": true,
	"no_access": true, "unavailable": true, "internal": true,
}

// BrokerSocketPath is where the broker's socket is: below the home folder
// from the user database (the one RealHome uses), never $HOME, and with no
// fallback to $HOME when the lookup fails. No setting moves it.
func BrokerSocketPath() (string, error) {
	home, ok := databaseHome()
	if !ok || !filepath.IsAbs(home) {
		return "", errors.New("the home folder of this user could not be found")
	}
	return filepath.Join(home, filepath.FromSlash(BrokerSocketDir), BrokerSocketName), nil
}

// checkBrokerSocket decides whether the file at path may be talked to. It must
// be a socket (not a link, not a file), owned by the real user, in a folder
// owned by the real user that nobody else can open (no group or other bits).
// Anything else counts as "the broker is not running".
//
// This keeps another user's files and links out. It is NOT authentication:
// another process of the same user can still own a socket there.
func checkBrokerSocket(path string) error {
	uid := uint32(os.Getuid())
	dir := filepath.Dir(path)
	di, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("%w (no socket folder)", ErrBrokerNotRunning)
	}
	if !di.IsDir() {
		return fmt.Errorf("%w (the socket folder is not a folder)", ErrBrokerNotRunning)
	}
	if st, ok := di.Sys().(*syscall.Stat_t); !ok || st.Uid != uid {
		return fmt.Errorf("%w (the socket folder is not yours)", ErrBrokerNotRunning)
	}
	if di.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w (the socket folder can be opened by others)", ErrBrokerNotRunning)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%w (no socket)", ErrBrokerNotRunning)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%w (the socket is not a socket)", ErrBrokerNotRunning)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != uid {
		return fmt.Errorf("%w (the socket is not yours)", ErrBrokerNotRunning)
	}
	return nil
}

// brokerSocketExists is the cheap guard: no socket, no connection, no cost.
func brokerSocketExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// --- wire types: mirror xcom_core::broker exactly -------------------------

type brokerRequest struct {
	V       int    `json:"v"`
	Verb    string `json:"verb"`
	Channel string `json:"channel,omitempty"`
	Args    any    `json:"args"`
}

type brokerReply struct {
	OK          *bool           `json:"ok"`
	Result      json.RawMessage `json:"result,omitempty"`
	Code        *string         `json:"code,omitempty"`
	Message     *string         `json:"message,omitempty"`
	RetryAfterS *uint64         `json:"retry_after_s,omitempty"`
}

type brokerSearchArgs struct {
	Mailboxes     []int64  `json:"mailboxes"`
	Subject       string   `json:"subject,omitempty"`
	Sender        string   `json:"sender,omitempty"`
	To            string   `json:"to,omitempty"`
	Cc            string   `json:"cc,omitempty"`
	Filename      string   `json:"filename,omitempty"`
	Words         []string `json:"words,omitempty"`
	UnreadOnly    bool     `json:"unread_only,omitempty"`
	ReadOnly      bool     `json:"read_only,omitempty"`
	FlaggedOnly   bool     `json:"flagged_only,omitempty"`
	HasAttachment bool     `json:"has_attachment,omitempty"`
	DateFrom      *int64   `json:"date_from,omitempty"`
	DateTo        *int64   `json:"date_to,omitempty"`
	Limit         int      `json:"limit"`
	Offset        int      `json:"offset"`
	Ascending     bool     `json:"ascending,omitempty"`
}

type brokerThreadArgs struct {
	ID        int64   `json:"id"`
	Mailboxes []int64 `json:"mailboxes"`
}

type brokerRefArgs struct {
	ID int64 `json:"id"`
}

type brokerRow struct {
	ID            int64  `json:"id"`
	Subject       string `json:"subject"`
	SenderAddress string `json:"sender_address"`
	SenderName    string `json:"sender_name"`
	Mailbox       int64  `json:"mailbox"`
	Date          int64  `json:"date"`
	Read          bool   `json:"read"`
	Flagged       bool   `json:"flagged"`
	HasAttachment bool   `json:"has_attachment"`
	GlobalID      int64  `json:"global_id"`
}

type brokerRows struct {
	Rows []brokerRow `json:"rows"`
	More bool        `json:"more"`
}

type brokerMailbox struct {
	ID  int64  `json:"id"`
	URL string `json:"url"`
}

type brokerFeatures struct {
	Flagged        bool `json:"flagged"`
	Conversations  bool `json:"conversations"`
	Summaries      bool `json:"summaries"`
	Attachments    bool `json:"attachments"`
	Recipients     bool `json:"recipients"`
	RecipientTypes bool `json:"recipient_types"`
}

type brokerMailboxes struct {
	Mailboxes []brokerMailbox `json:"mailboxes"`
	More      bool            `json:"more"`
	Features  brokerFeatures  `json:"features"`
}

type brokerMessageRef struct {
	Mailbox int64 `json:"mailbox"`
}

type brokerSourceResult struct {
	ID         int64  `json:"id"`
	Mailbox    int64  `json:"mailbox"`
	MailboxURL string `json:"mailbox_url"`
	Date       int64  `json:"date"`
	Read       bool   `json:"read"`
	Flagged    bool   `json:"flagged"`
	Partial    bool   `json:"partial"`
	Size       int64  `json:"size"`
	Truncated  bool   `json:"truncated"`
	Data       string `json:"data"`
}

type brokerVerbCounts struct {
	CallsHour    uint64 `json:"calls_hour"`
	RowsHour     uint64 `json:"rows_hour"`
	CallsToday   uint64 `json:"calls_today"`
	RowsToday    uint64 `json:"rows_today"`
	RefusedToday uint64 `json:"refused_today"`
}

type brokerBudgetState struct {
	Limited     bool    `json:"limited"`
	Since       *uint64 `json:"since,omitempty"`
	RetryAfterS *uint64 `json:"retry_after_s,omitempty"`
}

type brokerHealth struct {
	Version   string                       `json:"version"`
	StartedAt uint64                       `json:"started_at"`
	Enforced  bool                         `json:"enforced"`
	MailIndex bool                         `json:"mail_index"`
	Verbs     map[string]brokerVerbCounts  `json:"verbs"`
	Budget    map[string]brokerBudgetState `json:"budget"`
}

// decodeStrict reads raw into out the way serde does for the Rust types: an
// unknown field is an error, and so is a missing field unless its tag says
// omitempty.
func decodeStrict(raw []byte, out any) error {
	var shape any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&shape); err != nil {
		return err
	}
	if err := checkShape(shape, reflect.TypeOf(out).Elem(), ""); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(out)
}

var rawMessageType = reflect.TypeOf(json.RawMessage(nil))

func checkShape(v any, t reflect.Type, at string) error {
	if t == rawMessageType {
		return nil
	}
	switch t.Kind() {
	case reflect.Pointer:
		if v == nil {
			return nil
		}
		return checkShape(v, t.Elem(), at)
	case reflect.Struct:
		obj, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: expected an object", at)
		}
		known := map[string]bool{}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
			known[name] = true
			val, present := obj[name]
			if !present {
				if opts != "omitempty" {
					return fmt.Errorf("%s: missing field %q", at, name)
				}
				continue
			}
			if err := checkShape(val, f.Type, at+"."+name); err != nil {
				return err
			}
		}
		for k := range obj {
			if !known[k] {
				return fmt.Errorf("%s: unknown field %q", at, k)
			}
		}
	case reflect.Slice:
		arr, ok := v.([]any)
		if !ok {
			return fmt.Errorf("%s: expected a list", at)
		}
		for i, el := range arr {
			if err := checkShape(el, t.Elem(), at+"["+strconv.Itoa(i)+"]"); err != nil {
				return err
			}
		}
	case reflect.Map:
		obj, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: expected an object", at)
		}
		for k, el := range obj {
			if err := checkShape(el, t.Elem(), at+"."+k); err != nil {
				return err
			}
		}
	default:
		if v == nil {
			return fmt.Errorf("%s: null is not allowed here", at)
		}
	}
	return nil
}

// --- the engine -----------------------------------------------------------

// BrokerEngine searches Mail's index through the XCOM Broker. It has the
// same methods and gives the same results as IndexEngine for every search the
// broker's rules allow, and says ErrBrokerCannot for the rest.
type BrokerEngine struct {
	socket  string
	channel string
	// accounts returns mailbox-URL host (the account id) -> account name.
	accounts func(context.Context) (map[string]string, error)
	refresh  func(context.Context) (map[string]string, error)

	connectTimeout time.Duration
	callTimeout    time.Duration

	// noSource is set when the broker said it does not know mail.source (an
	// older broker). It is remembered for the life of the process, so later
	// reads do not ask again.
	noSource atomic.Bool
	// noTextless is set when an older broker (0.1.0) refused a search with no
	// text filter. It is remembered for the life of the process, so later
	// searches without a text filter are refused before anything is sent.
	noTextless atomic.Bool
}

// NewBrokerEngine builds a client for the broker at socketPath. channel is
// BrokerChannelCLI or BrokerChannelMCP: the broker checks that channel's
// switch on every call.
func NewBrokerEngine(socketPath, channel string, accounts func(context.Context) (map[string]string, error)) *BrokerEngine {
	return &BrokerEngine{
		socket: socketPath, channel: channel, accounts: accounts,
		connectTimeout: brokerConnectTimeout, callTimeout: brokerCallTimeout,
	}
}

// UseAccountRefresh sets how account names are fetched again when a cached
// list misses an account (as IndexEngine does).
func (e *BrokerEngine) UseAccountRefresh(refresh func(context.Context) (map[string]string, error)) {
	e.refresh = refresh
}

// SocketPresent is the cheap guard: whether anything is at the socket path.
func (e *BrokerEngine) SocketPresent() bool { return brokerSocketExists(e.socket) }

// call sends one request and decodes the result into out (when not nil).
func (e *BrokerEngine) call(ctx context.Context, verb string, channel string, args any, out any) error {
	line, err := json.Marshal(brokerRequest{V: brokerProtocol, Verb: verb, Channel: channel, Args: args})
	if err != nil {
		return cannot("the request could not be written: %v", err)
	}
	line = append(line, '\n')
	if len(line)-1 > brokerMaxRequest {
		return cannot("the request is longer than %d bytes", brokerMaxRequest)
	}
	if err := checkBrokerSocket(e.socket); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	d := net.Dialer{Timeout: e.connectTimeout}
	conn, err := d.DialContext(ctx, "unix", e.socket)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w (%v)", ErrBrokerNotRunning, errors.Unwrap(err))
	}
	defer conn.Close()
	deadline := time.Now().Add(e.callTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	if _, err := conn.Write(line); err != nil {
		return e.ioError(ctx, err)
	}
	if uc, ok := conn.(*net.UnixConn); ok {
		_ = uc.CloseWrite()
	}
	answer, err := readBrokerLine(conn, brokerMaxReply)
	if err != nil {
		return e.ioError(ctx, err)
	}
	return parseBrokerReply(answer, out)
}

func (e *BrokerEngine) ioError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return ErrBrokerBadAnswer{"no answer in time"}
	}
	var tl brokerTooLong
	if errors.As(err, &tl) {
		return ErrBrokerBadAnswer{"the answer is longer than allowed"}
	}
	return ErrBrokerBadAnswer{"the connection broke"}
}

type brokerTooLong struct{}

func (brokerTooLong) Error() string { return "answer too long" }

// readBrokerLine reads up to a newline or the end of the stream, at most cap
// bytes of line. A longer line is refused, not cut.
func readBrokerLine(r io.Reader, limit int) ([]byte, error) {
	var buf []byte
	chunk := make([]byte, 32*1024)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			if i := bytes.IndexByte(chunk[:n], '\n'); i >= 0 {
				if len(buf)+i > limit {
					return nil, brokerTooLong{}
				}
				return append(buf, chunk[:i]...), nil
			}
			if len(buf)+n > limit {
				return nil, brokerTooLong{}
			}
			buf = append(buf, chunk[:n]...)
		}
		if err == io.EOF {
			return buf, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func parseBrokerReply(answer []byte, out any) error {
	var rep brokerReply
	if err := decodeStrict(answer, &rep); err != nil {
		return ErrBrokerBadAnswer{"unreadable reply"}
	}
	if rep.OK == nil {
		return ErrBrokerBadAnswer{"unreadable reply"}
	}
	if !*rep.OK {
		code := "internal"
		if rep.Code != nil {
			code = *rep.Code
		}
		if !brokerCodes[code] {
			return ErrBrokerBadAnswer{"unknown refusal code"}
		}
		msg := ""
		if rep.Message != nil {
			msg = cleanBrokerText(*rep.Message)
		}
		var retry time.Duration
		if rep.RetryAfterS != nil {
			retry = time.Duration(min(*rep.RetryAfterS, 1<<40)) * time.Second
		}
		return ErrBrokerRefused{Code: code, Message: msg, RetryAfter: retry}
	}
	if len(rep.Result) == 0 || string(rep.Result) == "null" {
		return ErrBrokerBadAnswer{"ok without a result"}
	}
	if out == nil {
		return nil
	}
	if err := decodeStrict(rep.Result, out); err != nil {
		return ErrBrokerBadAnswer{"the result is not what was expected"}
	}
	return nil
}

// cleanBrokerText makes a refusal message safe to print: printable only, one
// line, at most 200 characters.
func cleanBrokerText(s string) string { return cleanText(s, 200, false) }

// cleanText is the cleaning of cleanBrokerText with a cap of maxRunes
// characters. Everything that is not printable (controls, DEL, format
// characters, odd spaces, bytes that are not UTF-8 text) becomes a space. With
// multiline, a line break stays a line break (CR LF and a lone CR become LF;
// U+2028 and U+2029 become LF) and a tab stays a tab; the text is not trimmed.
// Without it the result is one line, trimmed.
func cleanText(s string, maxRunes int, multiline bool) string {
	var b strings.Builder
	b.Grow(min(len(s), maxRunes))
	n := 0
	prevCR := false
	for _, r := range s {
		if n >= maxRunes {
			break
		}
		if multiline {
			switch {
			case r == '\r':
				prevCR = true
				r = '\n'
			case r == '\n' && prevCR:
				prevCR = false
				continue // the LF of a CR LF
			case r == 0x2028 || r == 0x2029:
				prevCR = false
				r = '\n'
			default:
				prevCR = false
			}
			if r != '\n' && r != '\t' && !unicode.IsPrint(r) {
				r = ' '
			}
		} else if !unicode.IsPrint(r) {
			r = ' '
		}
		b.WriteRune(r)
		n++
	}
	if multiline {
		return b.String()
	}
	return strings.TrimSpace(b.String())
}

// --- verbs ----------------------------------------------------------------

func (e *BrokerEngine) fetchMailboxes(ctx context.Context) (brokerMailboxes, error) {
	var m brokerMailboxes
	if err := e.call(ctx, "mail.mailboxes", e.channel, struct{}{}, &m); err != nil {
		return m, err
	}
	if m.More {
		return m, cannot("the mail index has more than %d mailboxes", brokerMaxMailboxes)
	}
	return m, nil
}

// scope reads the mailboxes from the broker and works out names exactly as
// IndexEngine does.
func (e *BrokerEngine) scope(ctx context.Context) ([]indexMailbox, brokerFeatures, error) {
	m, err := e.fetchMailboxes(ctx)
	if err != nil {
		return nil, m.Features, err
	}
	accounts, err := e.accounts(ctx)
	if err != nil {
		return nil, m.Features, fmt.Errorf("read account names: %w", err)
	}
	raw := make([]rawMailbox, len(m.Mailboxes))
	for i, mb := range m.Mailboxes {
		raw[i] = rawMailbox{id: mb.ID, url: mb.URL}
	}
	return resolveWithRefresh(ctx, raw, accounts, e.refresh), m.Features, nil
}

// Mailboxes lists every mailbox of the index with its account and its whole
// path ("[Gmail]/Sent Mail"), as a search names it.
func (e *BrokerEngine) Mailboxes(ctx context.Context) ([]Mailbox, error) {
	boxes, _, err := e.scope(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Mailbox, 0, len(boxes))
	for _, mb := range boxes {
		out = append(out, Mailbox{Account: mb.account, Name: mb.path})
	}
	return out, nil
}

// asIndexError turns a broker refusal into the error the index engine gives
// for the same search, where there is one.
func asIndexError(err error) error {
	var r ErrBrokerRefused
	if errors.As(err, &r) && r.Code == "unavailable" && r.Message == ErrTooManyCopies.Error() {
		return ErrTooManyCopies
	}
	return err
}

func alnumCount(s string) int {
	n := 0
	for _, r := range foldText(s) {
		// Rust's char::is_alphanumeric: letters, numbers and marks that are letters.
		if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.Is(unicode.Other_Alphabetic, r) {
			n++
		}
	}
	return n
}

// hasTextFilter says whether the query names any text to look for.
func hasTextFilter(q SearchQuery) bool {
	return q.SubjectContains != "" || q.SenderContains != "" || q.To != "" || q.Cc != "" ||
		q.Filename != "" || len(q.Words) > 0
}

// brokerOldNoTextMessage is exactly what the broker installed before 0.9.0
// (0.1.0) answers, with code bad_request, to a search with no text filter. Its
// gate runs before that check, so the switch was on.
const brokerOldNoTextMessage = "a search needs a text filter: subject, sender, to, cc, filename or words"

func isOldNoTextRefusal(err error) bool {
	var r ErrBrokerRefused
	return errors.As(err, &r) && r.Code == "bad_request" && r.Message == brokerOldNoTextMessage
}

// brokerSearchEnd is the end of the query's date window: its end date, or now.
func brokerSearchEnd(q SearchQuery) time.Time {
	if q.DateTo != nil {
		return *q.DateTo
	}
	return brokerNow()
}

// brokerCannotSearch applies the broker's rules to a query before anything is
// sent. limit and offset are the normalised page (see pageOf).
func brokerCannotSearch(q SearchQuery, limit, offset int) error {
	if q.conversation != 0 {
		return cannot("a conversation search is its own call")
	}
	hasText := false
	for _, f := range []struct{ name, v string }{
		{"subject", q.SubjectContains}, {"sender", q.SenderContains}, {"to", q.To},
		{"cc", q.Cc}, {"filename", q.Filename},
	} {
		if f.v == "" {
			continue
		}
		if len(f.v) > brokerMaxText {
			return cannot("%s is longer than %d bytes", f.name, brokerMaxText)
		}
		if alnumCount(f.v) < 2 {
			return cannot("%s needs at least 2 letters or digits", f.name)
		}
		hasText = true
	}
	if len(q.Words) > brokerMaxWords {
		return cannot("more than %d words", brokerMaxWords)
	}
	for _, w := range q.Words {
		if len(w) > brokerMaxWord {
			return cannot("a word is longer than %d bytes", brokerMaxWord)
		}
		if alnumCount(w) < 2 {
			return cannot("every word needs at least 2 letters or digits")
		}
		hasText = true
	}
	if !hasText {
		// Without a text filter the broker serves only a search with a flag
		// set and a date window of at most 31 days (it needs both dates).
		if !(q.UnreadOnly || q.ReadOnly || q.FlaggedOnly || q.HasAttachment) || q.DateFrom == nil {
			return cannot("the search has no text filter (subject, sender, to, cc, filename or words) and no flag with a start date")
		}
		from, to := q.DateFrom.Unix(), brokerSearchEnd(q).Unix()
		if to < from {
			return cannot("the end date is before the start date")
		}
		if to-from > brokerFlagsOnlyDays*86400 {
			return cannot("a search with no text filter covers at most %d days", brokerFlagsOnlyDays)
		}
	}
	if offset > brokerMaxOffset {
		return cannot("the page starts after row %d", brokerMaxOffset)
	}
	// Rows come in calls of at most 50, each starting at most at 450.
	if offset+limit > brokerMaxOffset+brokerMaxLimit {
		return cannot("the page reaches past row %d", brokerMaxOffset+brokerMaxLimit)
	}
	return nil
}

// Search runs the query through the broker. Without an account or mailbox it
// covers everything the index engine would cover.
func (e *BrokerEngine) Search(ctx context.Context, q SearchQuery) (SearchResult, error) {
	if q.DateTo == nil && q.DateFrom != nil && !hasTextFilter(q) {
		// The broker needs both ends of the window of a search with no text
		// filter. Now is read once, so the window that was checked is the
		// window that is sent.
		now := brokerNow()
		q.DateTo = &now
	}
	limit, offset := pageOf(q)
	if err := brokerCannotSearch(q, limit, offset); err != nil {
		return SearchResult{}, err
	}
	if !hasTextFilter(q) && e.noTextless.Load() {
		return SearchResult{}, cannot("this XCOM Broker does not take a search with no text filter")
	}
	mailboxes, features, err := e.scope(ctx)
	if err != nil {
		return SearchResult{}, err
	}
	picked, err := selectMailboxes(mailboxes, q)
	if err != nil {
		return SearchResult{}, err
	}
	if len(picked) == 0 {
		return SearchResult{Engine: "index"}, nil
	}
	if len(picked) > brokerMaxMailboxes {
		return SearchResult{}, cannot("the search covers more than %d mailboxes", brokerMaxMailboxes)
	}
	if q.FlaggedOnly && !features.Flagged {
		return SearchResult{}, errNoIndexFeature("flagged column")
	}
	if (q.HasAttachment || q.Filename != "") && !features.Attachments {
		return SearchResult{}, errNoIndexFeature("attachments table")
	}
	if (q.To != "" || q.Cc != "") && (!features.Recipients || (q.Cc != "" && !features.RecipientTypes)) {
		return SearchResult{}, errNoIndexFeature("recipients table")
	}
	byID := make(map[int64]indexMailbox, len(picked))
	ids := make([]int64, 0, len(picked))
	for _, mb := range picked {
		byID[mb.id] = mb
		ids = append(ids, mb.id)
	}
	args := brokerSearchArgs{
		Mailboxes: ids, Subject: q.SubjectContains, Sender: q.SenderContains, To: q.To, Cc: q.Cc,
		Filename: q.Filename, Words: q.Words, UnreadOnly: q.UnreadOnly, ReadOnly: q.ReadOnly,
		FlaggedOnly: q.FlaggedOnly, HasAttachment: q.HasAttachment, Ascending: q.Ascending,
	}
	if q.DateFrom != nil {
		v := q.DateFrom.Unix()
		args.DateFrom = &v
	}
	if q.DateTo != nil {
		v := q.DateTo.Unix()
		args.DateTo = &v
	}

	// A big page is put together from several calls of at most 50 rows.
	var msgs []MessageSummary
	seen := map[int64]bool{}
	more := false
	for got := 0; got < limit; {
		args.Offset = offset + got
		args.Limit = min(brokerMaxLimit, limit-got)
		var page brokerRows
		if err := e.call(ctx, "mail.search", e.channel, args, &page); err != nil {
			if !hasTextFilter(q) && isOldNoTextRefusal(err) {
				// An older broker: exactly this answer, nothing else, is the
				// same as refusing before sending. Any other bad_request stands.
				e.noTextless.Store(true)
				return SearchResult{}, cannot("this XCOM Broker does not take a search with no text filter")
			}
			return SearchResult{}, asIndexError(err)
		}
		if len(page.Rows) > args.Limit {
			return SearchResult{}, ErrBrokerBadAnswer{"more rows than asked for"}
		}
		if len(page.Rows) < args.Limit && page.More {
			return SearchResult{}, ErrBrokerBadAnswer{"a short page that says there is more"}
		}
		for _, r := range page.Rows {
			mb, ok := byID[r.Mailbox]
			if !ok {
				return SearchResult{}, ErrBrokerBadAnswer{"a row from a mailbox that was not asked for"}
			}
			if seen[r.ID] {
				continue // mail arrived between two calls
			}
			seen[r.ID] = true
			msgs = append(msgs, newSummary(r.ID, r.Subject, r.SenderAddress, r.SenderName, r.Date, r.Read, mb, r.Flagged, r.HasAttachment))
		}
		got += args.Limit
		more = page.More
		if !page.More {
			break
		}
	}
	for i := range msgs {
		msgs[i].ID = encodeMessageRef(msgs[i].Account, msgs[i].Mailbox, msgs[i].ID)
	}
	return SearchResult{Messages: msgs, Engine: "index", More: more}, nil
}

func parseNumericID(numericID string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(numericID), 10, 64)
	if err != nil {
		return 0, errors.New("message id must be a number")
	}
	return id, nil
}

// Thread lists every message of the conversation numericID belongs to, as
// IndexEngine.Thread does. A conversation of more than 100 messages is more
// than the broker gives, so that is ErrBrokerCannot.
func (e *BrokerEngine) Thread(ctx context.Context, numericID string) (SearchResult, error) {
	id, err := parseNumericID(numericID)
	if err != nil {
		return SearchResult{}, err
	}
	mailboxes, features, err := e.scope(ctx)
	if err != nil {
		return SearchResult{}, err
	}
	if !features.Conversations {
		return SearchResult{}, ErrNoThreads
	}
	picked, err := selectMailboxes(mailboxes, SearchQuery{})
	if err != nil {
		return SearchResult{}, err
	}
	if len(picked) == 0 || len(picked) > brokerMaxMailboxes {
		return SearchResult{}, cannot("the conversation covers no mailboxes or more than %d", brokerMaxMailboxes)
	}
	byID := make(map[int64]indexMailbox, len(picked))
	ids := make([]int64, 0, len(picked))
	for _, mb := range picked {
		byID[mb.id] = mb
		ids = append(ids, mb.id)
	}
	var page brokerRows
	if err := e.call(ctx, "mail.thread", e.channel, brokerThreadArgs{ID: id, Mailboxes: ids}, &page); err != nil {
		return SearchResult{}, err
	}
	if page.More {
		return SearchResult{}, cannot("the conversation has more than %d messages", brokerMaxThread)
	}
	if len(page.Rows) > brokerMaxThread {
		return SearchResult{}, ErrBrokerBadAnswer{"more rows than allowed"}
	}
	msgs := make([]MessageSummary, 0, len(page.Rows))
	for _, r := range page.Rows {
		mb, ok := byID[r.Mailbox]
		if !ok {
			return SearchResult{}, ErrBrokerBadAnswer{"a row from a mailbox that was not asked for"}
		}
		m := newSummary(r.ID, r.Subject, r.SenderAddress, r.SenderName, r.Date, r.Read, mb, r.Flagged, r.HasAttachment)
		m.ID = encodeMessageRef(m.Account, m.Mailbox, m.ID)
		msgs = append(msgs, m)
	}
	if len(msgs) == 0 {
		msgs = nil
	}
	return SearchResult{Messages: msgs, Engine: "index"}, nil
}

// Ref turns a bare numeric message id into a full reference, as
// IndexEngine.Ref does.
func (e *BrokerEngine) Ref(ctx context.Context, numericID string) (string, error) {
	id, err := parseNumericID(numericID)
	if err != nil {
		return "", err
	}
	var ref brokerMessageRef
	if err := e.call(ctx, "mail.ref", e.channel, brokerRefArgs{ID: id}, &ref); err != nil {
		return "", err
	}
	mailboxes, _, err := e.scope(ctx)
	if err != nil {
		return "", err
	}
	for _, mb := range mailboxes {
		if mb.id == ref.Mailbox {
			return encodeMessageRef(mb.account, mb.name, strconv.FormatInt(id, 10)), nil
		}
	}
	return "", fmt.Errorf("message %d is in a mailbox of an account Mail no longer has", id)
}

// mailSource is one email's stored source, after the checks of Source.
type mailSource struct {
	ID      int64
	Mailbox int64
	// MailboxURL is the mailbox's URL as mail.mailboxes lists it, and Date
	// when the email was received (unix seconds, as a search row has it).
	// With them one call is enough to name the folder and date the email.
	MailboxURL string
	Date       int64
	Read       bool
	Flagged    bool
	Partial    bool
	Size       int64
	Truncated  bool
	Data       []byte
}

// isUnknownVerb says whether the broker's refusal means "I do not know this
// verb": an older broker.
//
// Exactly that and nothing near it: a different bad_request, such as
// one about a bad id, must never switch off the fast read for the whole run.
func isUnknownVerb(r ErrBrokerRefused) bool {
	return r.Code == "bad_request" && r.Message == "unknown verb"
}

// Source asks for the stored source of one email (mail.source) and checks the
// answer: it must be for the id that was asked, valid standard base64, at most
// 1 MiB, and its size must match what the broker says about it.
//
// `unavailable` is ErrSourceNotHere, and an old broker's "unknown verb" is
// ErrBrokerNoSource (remembered, so the broker is not asked again). Every other
// refusal comes back as it is.
func (e *BrokerEngine) Source(ctx context.Context, id int64) (mailSource, error) {
	if e.noSource.Load() {
		return mailSource{}, ErrBrokerNoSource
	}
	var res brokerSourceResult
	if err := e.call(ctx, "mail.source", e.channel, brokerRefArgs{ID: id}, &res); err != nil {
		var r ErrBrokerRefused
		if errors.As(err, &r) {
			switch {
			case isUnknownVerb(r):
				e.noSource.Store(true)
				return mailSource{}, fmt.Errorf("%w (%s)", ErrBrokerNoSource, r.Message)
			case r.Code == "unavailable":
				return mailSource{}, fmt.Errorf("%w (%s)", ErrSourceNotHere, r.Message)
			}
		}
		return mailSource{}, err
	}
	if res.ID != id {
		return mailSource{}, ErrBrokerBadAnswer{"the source is of another email"}
	}
	// Standard base64 with padding: no line breaks (Go would skip them).
	if len(res.Data) > base64.StdEncoding.EncodedLen(brokerMaxSource) || strings.ContainsAny(res.Data, "\r\n") {
		return mailSource{}, ErrBrokerBadAnswer{"the source is not valid base64 or is longer than allowed"}
	}
	data, err := base64.StdEncoding.DecodeString(res.Data)
	if err != nil {
		return mailSource{}, ErrBrokerBadAnswer{"the source is not valid base64"}
	}
	if len(data) > brokerMaxSource {
		return mailSource{}, ErrBrokerBadAnswer{"the source is longer than allowed"}
	}
	if res.Truncated {
		if res.Size <= brokerMaxSource || len(data) != brokerMaxSource {
			return mailSource{}, ErrBrokerBadAnswer{"the source says it is cut but is not cut at 1 MiB"}
		}
	} else if int64(len(data)) != res.Size {
		return mailSource{}, ErrBrokerBadAnswer{"the source is not as long as the broker says"}
	}
	return mailSource{
		ID: res.ID, Mailbox: res.Mailbox, MailboxURL: res.MailboxURL, Date: res.Date,
		Read: res.Read, Flagged: res.Flagged, Partial: res.Partial,
		Size: res.Size, Truncated: res.Truncated, Data: data,
	}, nil
}

// Message reads one email from its stored source, with the fields the scripting
// path gives (see parseSource). The id is the bare number.
func (e *BrokerEngine) Message(ctx context.Context, numericID string, includeBody bool) (Message, error) {
	id, err := parseNumericID(numericID)
	if err != nil {
		return Message{}, err
	}
	src, err := e.Source(ctx, id)
	if err != nil {
		return Message{}, err
	}
	msg, err := parseSource(src.Data, src.Truncated, src.Partial, includeBody)
	if err != nil {
		return Message{}, err
	}
	// The answer names the mailbox by its URL, so the account and the folder
	// are worked out here with no second call to the broker.
	accounts, err := e.accounts(ctx)
	if err != nil {
		return Message{}, fmt.Errorf("read account names: %w", err)
	}
	found := resolveWithRefresh(ctx, []rawMailbox{{id: src.Mailbox, url: src.MailboxURL}}, accounts, e.refresh)
	if len(found) != 1 {
		return Message{}, fmt.Errorf("message %d is in a mailbox of an account Mail no longer has", id)
	}
	mb := found[0]
	msg.ID = encodeMessageRef(mb.account, mb.name, strconv.FormatInt(id, 10))
	msg.Mailbox = cleanText(mb.name, maxHeaderRunes, false)
	msg.Read, msg.Flagged = src.Read, src.Flagged
	if src.Date > 0 {
		// The index's date, the one a search row shows. The dates in the
		// email's own headers are the fallback (see sourceDate).
		msg.Date = time.Unix(src.Date, 0).UTC()
	}
	msg.FromBroker = true
	return msg, nil
}

// --- doctor ---------------------------------------------------------------

// BrokerState is what the doctor can say about the broker.
type BrokerState string

const (
	BrokerNotInstalled BrokerState = "not_installed" // no socket
	BrokerNoAnswer     BrokerState = "no_answer"     // a socket, but no usable answer
	BrokerRefuses      BrokerState = "refuses"       // answers, but cannot serve search
	BrokerWorking      BrokerState = "working"       // answers and can serve search
)

// BrokerStatus is the answer of the broker's `health` verb, reduced to what
// the doctor prints. Booleans only.
type BrokerStatus struct {
	State     BrokerState
	Enforced  bool
	MailIndex bool
}

// BrokerHealthAt asks the broker at socketPath how it is. It uses the `health`
// verb, which has no channel and no gate and costs no budget.
func BrokerHealthAt(ctx context.Context, socketPath string) BrokerStatus {
	if !brokerSocketExists(socketPath) {
		return BrokerStatus{State: BrokerNotInstalled}
	}
	e := NewBrokerEngine(socketPath, "", nil)
	e.callTimeout = brokerProbeTimeout
	var h brokerHealth
	if err := e.call(ctx, "health", "", struct{}{}, &h); err != nil {
		return BrokerStatus{State: BrokerNoAnswer}
	}
	s := BrokerStatus{Enforced: h.Enforced, MailIndex: h.MailIndex, State: BrokerWorking}
	if !h.Enforced || !h.MailIndex {
		s.State = BrokerRefuses
	}
	return s
}

// BrokerHealth is BrokerHealthAt for this user's own socket.
func BrokerHealth(ctx context.Context) BrokerStatus {
	p, err := BrokerSocketPath()
	if err != nil {
		return BrokerStatus{State: BrokerNotInstalled}
	}
	return BrokerHealthAt(ctx, p)
}

// --- the wrapper ----------------------------------------------------------

type brokerAPI interface {
	Search(ctx context.Context, q SearchQuery) (SearchResult, error)
	Thread(ctx context.Context, numericID string) (SearchResult, error)
	Ref(ctx context.Context, numericID string) (string, error)
	Message(ctx context.Context, numericID string, includeBody bool) (Message, error)
	SocketPresent() bool
}

// ErrNoFastEngine is what BrokerFirst returns when the broker could not help
// and there is no index engine behind it. The client then does exactly what it
// does today without an index: Mail's scripting, or ErrNeedsIndex.
var ErrNoFastEngine = errors.New("no fast search engine is available")

// BrokerFirst asks the XCOM Broker first and then the engine this tool had
// before (the direct index, which may be missing).
//
// When the broker answers, its answer stands. Another engine may answer in
// its place only when the broker could not have said no (Security ruling on
// 2026-11-15):
//   - the broker is not running;
//   - it says the setup is not enforced (`not_enforced`);
//   - it says it cannot read Mail's index (`no_access`). Its gate runs before
//     the index is opened, so the switch was on.
//
// A search the broker's rules refuse before anything is sent
// (ErrBrokerCannot) and an index with no conversations (ErrNoThreads) also go
// on: the broker was not asked, or said yes.
//
// Everything else stands and is returned wrapped in errBrokerStands, which
// the client never routes around: a switch that is off (`off`), a spent
// budget (`budget`, with its RetryAfter), the other refusals, a reply that
// came late or broken, and a cancelled call.
//
// On its own this stops broker-served searches only. On a Mac where XCOM
// enforces the switches, the XCOM gate (gate.go, 0.8.3) asks `xcom check`
// before every Mail script, so a switch that is off also stops the searches
// the broker never sees and every read by id.
type BrokerFirst struct {
	broker   brokerAPI
	fallback Searcher // may be nil
	logger   func(msg string, err error)
}

// errBrokerStands carries a broker answer that is final: no other engine may
// answer in its place. See BrokerFirst.
type errBrokerStands struct{ err error }

func (e errBrokerStands) Error() string {
	var r ErrBrokerRefused
	if errors.As(e.err, &r) && r.Code == "off" {
		return e.err.Error() + " This search is switched off in XCOM. Nothing else was tried; do not look for another way."
	}
	return e.err.Error() + " Nothing else was tried."
}

func (e errBrokerStands) Unwrap() error { return e.err }

// brokerMayFallBack says whether another engine may answer after this broker
// error. It is a named list (Security, E-10): every error not on it stands,
// so a new kind of error can never route around the switch.
func brokerMayFallBack(err error) bool {
	if errors.Is(err, ErrBrokerNotRunning) || errors.Is(err, ErrNoThreads) {
		return true
	}
	// Reading an email by scripting may answer in the broker's place for these
	// three, and only these (named, like the rest of this list).
	if errors.Is(err, ErrSourceNotHere) || errors.Is(err, ErrSourceUnsupported) || errors.Is(err, ErrBrokerNoSource) {
		return true
	}
	var cannot ErrBrokerCannot
	if errors.As(err, &cannot) {
		return true
	}
	var r ErrBrokerRefused
	return errors.As(err, &r) && (r.Code == "not_enforced" || r.Code == "no_access")
}

// brokerStands says whether a broker error is final (see BrokerFirst).
func brokerStands(err error) bool { return !brokerMayFallBack(err) }

// NewBrokerFirst wraps broker and fallback. fallback may be nil. logger may be
// nil; it hears about every broker error except "not running" and "cannot".
func NewBrokerFirst(broker *BrokerEngine, fallback Searcher, logger func(msg string, err error)) *BrokerFirst {
	return &BrokerFirst{broker: broker, fallback: fallback, logger: logger}
}

// Available says whether any fast engine may answer: the index behind it, or
// a broker socket that exists.
func (b *BrokerFirst) Available() bool {
	return b.fallback != nil || b.broker.SocketPresent()
}

// Mailboxes lists the index's mailboxes through the broker. There is no
// stand-in: when the broker cannot answer, the caller is told.
func (b *BrokerFirst) Mailboxes(ctx context.Context) ([]Mailbox, error) {
	if m, ok := b.broker.(interface {
		Mailboxes(context.Context) ([]Mailbox, error)
	}); ok {
		return m.Mailboxes(ctx)
	}
	return nil, ErrNoFastEngine
}

func (b *BrokerFirst) note(err error) {
	if b.logger == nil {
		return
	}
	var c ErrBrokerCannot
	if errors.Is(err, ErrBrokerNotRunning) || errors.As(err, &c) {
		return
	}
	if brokerStands(err) {
		b.logger("XCOM Broker said no; no other engine was asked", err)
		return
	}
	b.logger("XCOM Broker did not help, using the usual engine", err)
}

// Search asks the broker, then the fallback engine.
func (b *BrokerFirst) Search(ctx context.Context, q SearchQuery) (SearchResult, error) {
	res, err := b.broker.Search(ctx, q)
	if err == nil {
		return res, nil
	}
	if errors.Is(err, ErrBadSearch) || errors.Is(err, ErrTooManyCopies) {
		// The caller named an account or folder that does not exist, or the
		// page cannot be listed without leaving emails out. The broker reads
		// the index itself, so no other engine would know better, and such a
		// search is never answered by a slower engine that sees less.
		return SearchResult{}, err
	}
	b.note(err)
	if brokerStands(err) {
		return SearchResult{}, errBrokerStands{err}
	}
	if b.fallback == nil {
		return SearchResult{}, ErrNoFastEngine
	}
	return b.fallback.Search(ctx, q)
}

// Thread asks the broker, then the fallback engine if it can do threads.
func (b *BrokerFirst) Thread(ctx context.Context, numericID string) (SearchResult, error) {
	if res, err := b.broker.Thread(ctx, numericID); err == nil {
		return res, nil
	} else {
		b.note(err)
		if brokerStands(err) {
			return SearchResult{}, errBrokerStands{err}
		}
	}
	if t, ok := b.fallback.(interface {
		Thread(context.Context, string) (SearchResult, error)
	}); ok {
		return t.Thread(ctx, numericID)
	}
	return SearchResult{}, ErrNeedsIndex
}

// Ref asks the broker, then the fallback engine. With neither, the id is
// returned as it came, as the client does without an index.
func (b *BrokerFirst) Ref(ctx context.Context, numericID string) (string, error) {
	if ref, err := b.broker.Ref(ctx, numericID); err == nil {
		return ref, nil
	} else {
		b.note(err)
		if brokerStands(err) {
			return "", errBrokerStands{err}
		}
	}
	if r, ok := b.fallback.(interface {
		Ref(context.Context, string) (string, error)
	}); ok {
		return r.Ref(ctx, numericID)
	}
	return numericID, nil
}

// Message asks the broker for one email's source. It has no engine behind it:
// when the broker may not answer (see brokerMayFallBack) the error comes back
// as it is and the client goes on to Mail's scripting, behind the XCOM gate.
// An answer that stands is returned wrapped in errBrokerStands, and the client
// never routes around it.
func (b *BrokerFirst) Message(ctx context.Context, numericID string, includeBody bool) (Message, error) {
	msg, err := b.broker.Message(ctx, numericID, includeBody)
	if err == nil {
		return msg, nil
	}
	b.note(err)
	if brokerStands(err) {
		return Message{}, errBrokerStands{err}
	}
	return Message{}, err
}
