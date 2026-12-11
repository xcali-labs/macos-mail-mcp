package mail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"
)

var emailRegex = regexp.MustCompile(`^[A-Za-z0-9.!#$%&'*+/=?^_` + "`" + `{|}~-]+@[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)+$`)

const (
	messageRefPrefix = "mref:"
	maxBodyRunes     = 20000
)

type messageRef struct {
	Account   string
	Mailbox   string
	NumericID string
}

type Client struct {
	runner    ScriptRunner
	logger    *slog.Logger
	index     Searcher
	indexOnly bool

	accountsMu sync.Mutex
	accountIDs map[string]string

	recipients RecipientChecker
	allowFile  string
	auditFile  string

	waitBudget time.Duration
	sleep      func(context.Context, time.Duration) error

	profile *ProfileStore
	sent    SentLister

	// Attachments: where save_attachment writes, the runner for macOS's own
	// text converters, and how a saved file is marked as downloaded.
	save       SaveFolders
	commands   CommandRunner
	quarantine func(ctx context.Context, path string) error
	attCache   attachmentCache
}

// mailWaitBudget is how long one tool call waits for a busy Mail. The client's
// own tool timeout must be longer (Jan: toolCallTimeoutSeconds 300).
const mailWaitBudget = 4 * time.Minute

const mailProbeScript = `with timeout of 8 seconds
	tell application "Mail" to count of every account
end timeout`

// The tool passes these to the model. The first means it is safe to call again;
// the second means it must look before repeating.
var (
	ErrMailBusy   = errors.New("mail_busy: Apple Mail is still busy syncing. Nothing was changed. Call this tool again")
	ErrMailUnsure = errors.New("mail_unsure: Apple Mail did not finish in time, so this may or may not have happened. Do not repeat it yet: search Drafts or the folder first, and repeat it only if it is not there")
)

// RecipientChecker answers whether an address is one the user has sent mail to.
// Mail's address table alone will not do: a stranger's address enters it the
// moment their email arrives, so an attacker would be on the list.
type RecipientChecker interface {
	KnownRecipient(ctx context.Context, address string) (bool, error)
}

// UseRecipientCheck sets who new drafts may go to: addresses from the checker,
// the user's own addresses, and one address per line in allowFile.
func (c *Client) UseRecipientCheck(r RecipientChecker, allowFile string) {
	c.recipients = r
	c.allowFile = allowFile
}

// UseAuditFile records every change to Mail in path, one JSON line each, with
// no message text. A failure to write it never blocks the action.
func (c *Client) UseAuditFile(path string) {
	c.auditFile = path
}

func (c *Client) audit(action string, fields map[string]any) {
	if c.auditFile == "" {
		return
	}
	fields["action"] = action
	fields["time"] = time.Now().UTC().Format(time.RFC3339)
	line, err := json.Marshal(fields)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(c.auditFile), 0o700)
	}
	if err == nil {
		var f *os.File
		if f, err = os.OpenFile(c.auditFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			defer f.Close()
			_, err = f.Write(append(line, '\n'))
		}
	}
	if err != nil {
		c.logger.Warn("audit log write failed", slog.String("error", err.Error()))
	}
}

// recipientConfirmLimit caps how many sent emails knownRecipientViaIndex
// reads to confirm an exact match. Past it the answer is "not known", which
// errs toward the warning (MCP) or the refusal (CLI), never toward a pass.
const recipientConfirmLimit = 10

// knownRecipientViaIndex asks the index (including XCOM Broker when direct index
// access is off) whether the user has sent mail to addr, looking in every Sent
// and All Mail folder.
//
// Only mail the user sent counts: a hit's From header, as the source parser
// read it (sentByOwn), must be exactly one address, one of own, the user's own addresses from Mail (never the allow file). Gmail's All Mail holds
// received mail too, so without this one incoming email that names its own
// address in To would vouch for itself. An own list that could not
// be read (nil or empty) makes the answer unchecked, never known.
//
// The index's recipient search is a "contains" match on the address and the
// display name, so ria.santos@example.com would hit a sent maria.santos@example.com.
// A hit is only a candidate: the email is read and one of its To or Cc
// addresses must equal addr, case folded. An email the user only Bcc'd counts
// as not known (the warning errs on the safe side).
func (c *Client) knownRecipientViaIndex(ctx context.Context, addr string, own map[string]bool) (bool, error) {
	want := strings.ToLower(strings.TrimSpace(addr))
	if want == "" {
		return false, nil
	}
	if len(own) == 0 {
		return false, errOwnAddressesUnread
	}
	reader, ok := c.index.(interface {
		Message(ctx context.Context, numericID string, includeBody bool) (Message, error)
	})
	if !ok {
		return false, errors.New("the mail index cannot read an email to confirm a recipient here")
	}
	boxes, err := c.IndexMailboxes(ctx)
	if err != nil {
		return false, err
	}
	seen := map[string]bool{}
	var sentFolders []string
	for _, mb := range boxes {
		if !isSentMailbox(mb.Name) && !isAllMail(leafName(mb.Name)) {
			continue
		}
		if k := foldText(mb.Name); !seen[k] {
			seen[k] = true
			sentFolders = append(sentFolders, mb.Name)
		}
	}
	if len(sentFolders) == 0 {
		return false, nil
	}
	read := map[string]bool{}
	var readErr error
	for _, folder := range sentFolders {
		res, err := c.SearchMessages(ctx, SearchQuery{To: want, Mailbox: folder, MailboxExact: true, Limit: recipientConfirmLimit})
		if err != nil {
			return false, err
		}
		for _, m := range res.Messages {
			id := numericPart(m.ID)
			if read[id] {
				continue
			}
			if len(read) >= recipientConfirmLimit {
				return false, readErr
			}
			read[id] = true
			msg, err := reader.Message(ctx, id, false)
			if err != nil {
				readErr = err
				continue
			}
			if !sentByOwn(msg, own) {
				continue // not mail the user sent: received mail never vouches
			}
			if hasExactAddress(append(append([]string{}, msg.Recipients...), msg.CC...), want) {
				return true, nil
			}
		}
	}
	// An email that could not be read might have been the exact one: that is
	// a check not made, not a "no".
	return false, readErr
}

// hasExactAddress says whether one of list is the address want (lower case),
// compared whole and case folded. An entry may be "Name <address>".
func hasExactAddress(list []string, want string) bool {
	for _, raw := range list {
		if bareAddress(raw) == strings.ToLower(want) {
			return true
		}
	}
	return false
}

// bareAddress is the address in raw ("Name <address>" or "address"), trimmed
// and in lower case.
func bareAddress(raw string) string {
	a := strings.TrimSpace(raw)
	if i := strings.LastIndex(a, "<"); i >= 0 {
		if j := strings.LastIndex(a, ">"); j > i {
			a = a[i+1 : j]
		}
	}
	return strings.ToLower(strings.TrimSpace(a))
}

// sentByOwn says whether msg was sent from one of own: its From header, as
// the source parser read it, is exactly one address and that address is in
// own (msg.FromAddress, set by parseSource only). Sender is for display and
// never decides: it is rebuilt text (names unquoted, encoded words decoded,
// cut at a length), so a crafted name or a cut could hide another address in
// it. A From the parser cannot read, two mailboxes, an empty header, and an
// email read through Mail's scripting (no source) do not count. bareAddress
// stays for the To and Cc compare.
func sentByOwn(msg Message, own map[string]bool) bool {
	a := strings.ToLower(strings.TrimSpace(msg.FromAddress))
	return a != "" && own[a]
}

// errOwnAddressesUnread makes an index "written to" answer unchecked when
// Mail did not give the user's own addresses.
var errOwnAddressesUnread = errors.New("Mail did not give the user's own addresses, so sent mail cannot be told from received mail")

// ownAddresses asks Mail for the user's own addresses, in lower case. A
// failure other than a switched-off gate gives a nil set and a nil error: the
// caller treats what depends on it as unchecked. A gate error is returned.
func (c *Client) ownAddresses(ctx context.Context) (map[string]bool, error) {
	raw, err := c.runScript(ctx, buildOwnAddressesScript())
	if err != nil {
		if IsGateError(err) {
			return nil, err
		}
		return nil, nil
	}
	own := map[string]bool{}
	for _, a := range strings.Split(raw, RecordSep) {
		if a = strings.ToLower(strings.TrimSpace(a)); a != "" {
			own[a] = true
		}
	}
	return own, nil
}

// checkRecipients fails closed: with no checker and no allow file, only the user's
// own addresses pass.
func (c *Client) checkRecipients(ctx context.Context, addrs []string) error {
	allowed := c.allowFileAddresses()
	// A check that could not be made is not a "no" (U1: errors are honest): if
	// Mail did not answer for the own addresses, or the lookup of sent mail
	// failed, an address not known is refused with that reason instead.
	checkFailed := false
	own, err := c.ownAddresses(ctx)
	if err != nil {
		return err // the switch is off: say that, not something about recipients
	}
	if own == nil {
		checkFailed = true
	}
	for a := range own {
		allowed[a] = true
	}
	for _, addr := range addrs {
		a := strings.ToLower(strings.TrimSpace(addr))
		if allowed[a] {
			continue
		}
		known := false
		if c.recipients != nil {
			ok, err := c.recipients.KnownRecipient(ctx, a)
			if err != nil {
				c.logger.Warn("recipient check failed", slog.String("error", err.Error()))
				checkFailed = true
			}
			known = ok && err == nil
		} else if c.HasIndex() {
			ok, err := c.knownRecipientViaIndex(ctx, a, own)
			if err != nil {
				c.logger.Warn("broker recipient check failed", slog.String("error", err.Error()))
				checkFailed = true
			}
			known = ok && err == nil
		}
		if !known && checkFailed {
			return fmt.Errorf("nothing was saved: Mail did not answer when asked whether %s is someone the user has written to. Try again in a moment", addr)
		}
		if !known {
			return fmt.Errorf("nothing was saved: %s is not someone the user has written to before. Tell the user this. To write to a new address they must start the email themselves in Apple Mail", addr)
		}
	}
	return nil
}

// allowFileAddresses is the owner's allow file, one address per line, in
// lower case. A missing file is none.
func (c *Client) allowFileAddresses() map[string]bool {
	allowed := map[string]bool{}
	if c.allowFile != "" {
		if data, err := os.ReadFile(c.allowFile); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if a := strings.ToLower(strings.TrimSpace(line)); a != "" && !strings.HasPrefix(a, "#") {
					allowed[a] = true
				}
			}
		}
	}
	return allowed
}

// checkDraftRecipients checks recipients for an unsent draft.
//
// With allowNew false (the CLI draft command) it is checkRecipients: an
// address the user has never written to is refused and nothing is saved.
//
// With allowNew true (the MCP create_draft and forward_draft tools) an XCOM
// switch that is off still stops the draft, but any valid address is
// saved. Every address the user has never written to, and every address that
// could not be checked, is named in the warning returned with the draft, so
// the person sees it before pressing Send. Nothing is ever sent.
func (c *Client) checkDraftRecipients(ctx context.Context, addrs []string, allowNew bool) (string, error) {
	if !allowNew {
		return "", c.checkRecipients(ctx, addrs)
	}
	fresh, unchecked, err := c.classifyRecipients(ctx, addrs)
	if err != nil {
		return "", err
	}
	return newRecipientWarning(fresh, unchecked), nil
}

// classifyRecipients names, among addrs, those the user has never written to
// (fresh) and those that could not be checked (unchecked). Own addresses and
// the allow file pass. The only error is an XCOM switch that is off.
func (c *Client) classifyRecipients(ctx context.Context, addrs []string) (fresh, unchecked []string, err error) {
	if err := c.allowed(ctx); err != nil {
		return nil, nil, err
	}
	allowed := c.allowFileAddresses()
	own, err := c.ownAddresses(ctx)
	if err != nil {
		return nil, nil, err
	}
	for a := range own {
		allowed[a] = true
	}
	seen := map[string]bool{}
	for _, addr := range addrs {
		a := strings.ToLower(strings.TrimSpace(addr))
		if allowed[a] || seen[a] {
			continue
		}
		seen[a] = true
		known, failed := false, false
		if c.recipients != nil {
			ok, err := c.recipients.KnownRecipient(ctx, a)
			if err != nil && c.logger != nil {
				c.logger.Warn("recipient check failed", slog.String("error", err.Error()))
			}
			known, failed = ok && err == nil, err != nil
		} else if c.HasIndex() {
			ok, err := c.knownRecipientViaIndex(ctx, a, own)
			if err != nil && c.logger != nil {
				c.logger.Warn("broker recipient check failed", slog.String("error", err.Error()))
			}
			known, failed = ok && err == nil, err != nil
		}
		switch {
		case known:
		case failed:
			unchecked = append(unchecked, strings.TrimSpace(addr))
		default:
			fresh = append(fresh, strings.TrimSpace(addr))
		}
	}
	return fresh, unchecked, nil
}

// newRecipientWarning is the sentence the draft tools return when an address
// is new to the user, or could not be checked. "" when every address is
// known.
func newRecipientWarning(fresh, unchecked []string) string {
	var parts []string
	switch len(fresh) {
	case 0:
	case 1:
		parts = append(parts, "New recipient: the user has never written to "+fresh[0]+".")
	default:
		parts = append(parts, "New recipients: the user has never written to "+strings.Join(fresh, ", ")+".")
	}
	if len(unchecked) > 0 {
		parts = append(parts, "Could not check whether the user has written to "+strings.Join(unchecked, ", ")+" before: treat it as new.")
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " ") + " Tell the user, and ask them to check the To and Cc fields in Apple Mail before pressing Send."
}

// Searcher is the fast search engine. The client falls back to Mail's
// scripting when it fails, so a missing permission never stops search.
type Searcher interface {
	Search(ctx context.Context, q SearchQuery) (SearchResult, error)
}

// UseIndex turns on the fast engine. With indexOnly a failure is returned
// instead of falling back.
func (c *Client) UseIndex(s Searcher, indexOnly bool) {
	c.index = s
	c.indexOnly = indexOnly
}

// IndexMailboxes lists every mailbox the index knows, with its account and
// its whole path. It needs the XCOM Broker: a batch must see the same folder
// names a search is scoped with.
func (c *Client) IndexMailboxes(ctx context.Context) ([]Mailbox, error) {
	if m, ok := c.index.(interface {
		Mailboxes(context.Context) ([]Mailbox, error)
	}); ok {
		return m.Mailboxes(ctx)
	}
	return nil, errors.New("the mail index cannot list its folders here")
}

// AccountIDs maps Mail's account ids to account names, cached after the first
// success. The index engine needs it: mailbox URLs carry only the id.
func (c *Client) AccountIDs(ctx context.Context) (map[string]string, error) {
	c.accountsMu.Lock()
	defer c.accountsMu.Unlock()
	if c.accountIDs != nil {
		return c.accountIDs, nil
	}
	raw, err := c.runScript(ctx, buildAccountIDsScript())
	if err != nil {
		return nil, err
	}
	ids := map[string]string{}
	for _, row := range strings.Split(raw, RecordSep) {
		parts := strings.Split(row, FieldSep)
		if len(parts) == 2 && parts[0] != "" {
			ids[parts[0]] = parts[1]
		}
	}
	c.accountIDs = ids
	return ids, nil
}

type API interface {
	ListAccounts(ctx context.Context) ([]Account, error)
	ListMailboxes(ctx context.Context, account string) ([]Mailbox, error)
	SearchMessages(ctx context.Context, q SearchQuery) (SearchResult, error)
	GetMessage(ctx context.Context, messageID string, includeBody bool) (Message, error)
	CreateDraft(ctx context.Context, input ComposeInput) (DraftResult, error)
	ReplyDraft(ctx context.Context, input ReplyInput) (ReplyResult, error)
	MoveMessage(ctx context.Context, messageID, targetMailbox string) error
	GetUnreadCount(ctx context.Context, account string) (UnreadCounts, error)
	GetProfile() (Profile, error)
	SaveVoice(ctx context.Context, voice string) error
	Remember(ctx context.Context, text string) (Rule, error)
	Forget(number int) error
	SampleSentMail(ctx context.Context, page int) ([]SentSample, error)
	ReadAttachment(ctx context.Context, messageID string, number, start int) (AttachmentText, error)
	SaveAttachment(ctx context.Context, messageID string, number int) (SavedAttachment, error)
}

func NewClient(runner ScriptRunner, logger *slog.Logger) *Client {
	if runner == nil {
		runner = NewOsaScriptRunnerFromEnv()
	}
	if logger == nil {
		logger = slog.Default()
	}
	c := &Client{runner: runner, logger: logger, waitBudget: mailWaitBudget, sleep: sleepContext, commands: execCommandRunner{}}
	c.quarantine = c.quarantineWithXattr
	return c
}

func (c *Client) ListAccounts(ctx context.Context) ([]Account, error) {
	raw, err := c.runScript(ctx, buildListAccountsScript())
	if err != nil {
		return nil, err
	}
	if raw == "" {
		return nil, nil
	}
	names := strings.Split(raw, RecordSep)
	accounts := make([]Account, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		accounts = append(accounts, Account{Name: name})
	}
	return accounts, nil
}

func (c *Client) ListMailboxes(ctx context.Context, account string) ([]Mailbox, error) {
	if strings.TrimSpace(account) == "" {
		return nil, errors.New("account is required")
	}
	raw, err := c.runScript(ctx, buildListMailboxesScript(account))
	if err != nil {
		return nil, err
	}
	if raw == "" {
		return nil, nil
	}
	rows := strings.Split(raw, RecordSep)
	out := make([]Mailbox, 0, len(rows))
	for _, row := range rows {
		parts := strings.Split(row, FieldSep)
		if len(parts) != 2 {
			continue
		}
		unread, _ := strconv.Atoi(parts[1])
		out = append(out, Mailbox{Account: account, Name: parts[0], UnreadCount: unread})
	}
	return out, nil
}

// SearchMessages uses the index when it can and Mail's scripting otherwise.
func (c *Client) SearchMessages(ctx context.Context, q SearchQuery) (SearchResult, error) {
	if q.Limit <= 0 {
		q.Limit = 50
	}
	if q.Limit > maxSearchLimit {
		q.Limit = maxSearchLimit
	}
	if q.DateFrom != nil && q.DateTo != nil && q.DateFrom.After(*q.DateTo) {
		return SearchResult{}, errors.New("date_from must be before or equal to date_to")
	}

	fallback := false
	if c.index != nil {
		res, err := c.index.Search(ctx, q)
		switch {
		case err == nil:
			return res, nil
		case errors.Is(err, ErrNoFastEngine):
			// The XCOM Broker did not help and there is no index: the same
			// as having no fast engine at all.
		case errors.Is(err, ErrBadSearch) || errors.Is(err, ErrTooManyCopies) || c.indexOnly:
			return SearchResult{}, err
		case errors.As(err, new(errBrokerStands)):
			// The XCOM Broker said no (the switch is off, the budget is
			// spent, ...). Mail's scripting must not answer in its place.
			return SearchResult{}, err
		default:
			c.logger.Warn("index search failed, using Mail scripting", slog.String("error", err.Error()))
			fallback = true
		}
	}
	if q.NeedsIndex() {
		return SearchResult{}, ErrNeedsIndex
	}

	var res SearchResult
	var err error
	if strings.TrimSpace(q.Account) == "" {
		res, err = c.searchEveryAccountViaMail(ctx, q)
	} else {
		res, err = c.searchViaMail(ctx, q)
	}
	if err != nil {
		return SearchResult{}, err
	}
	res.Engine = "mail"
	res.Fallback = fallback
	return res, nil
}

func (c *Client) searchEveryAccountViaMail(ctx context.Context, q SearchQuery) (SearchResult, error) {
	accounts, err := c.ListAccounts(ctx)
	if err != nil {
		return SearchResult{}, err
	}
	var all SearchResult
	for _, a := range accounts {
		one := q
		one.Account = a.Name
		res, err := c.searchViaMail(ctx, one)
		if IsGateError(err) {
			// The XCOM gate said no: that is the answer, never an
			// empty result for one account.
			return SearchResult{}, err
		}
		if err != nil {
			c.logger.Warn("account search failed", slog.String("account", a.Name), slog.String("error", err.Error()))
			all.Truncated = true
			continue
		}
		all.Messages = append(all.Messages, res.Messages...)
		all.Scanned += res.Scanned
		all.MailboxSize += res.MailboxSize
		all.Truncated = all.Truncated || res.Truncated
	}
	sort.SliceStable(all.Messages, func(i, j int) bool { return all.Messages[i].Date.After(all.Messages[j].Date) })
	if len(all.Messages) > q.Limit {
		all.Messages = all.Messages[:q.Limit]
		all.More = true
	}
	return all, nil
}

func (c *Client) searchViaMail(ctx context.Context, q SearchQuery) (SearchResult, error) {
	if q.Mailbox == "" {
		q.Mailbox = defaultMailbox
	}
	raw, err := c.runScript(ctx, buildSearchMessagesScript(q))
	if err != nil {
		return SearchResult{}, err
	}
	res := parseSearchResult(raw)
	// Re-check every row: a message that arrived mid-search shifts positions,
	// so the script's filter may have looked at a neighbour.
	kept := res.Messages[:0]
	for _, msg := range res.Messages {
		if matchesQuery(msg, q) {
			msg.Account = q.Account
			msg.ID = encodeMessageRef(q.Account, msg.Mailbox, msg.ID)
			kept = append(kept, msg)
		}
	}
	res.Messages = kept
	return res, nil
}

func matchesQuery(m MessageSummary, q SearchQuery) bool {
	if q.UnreadOnly && m.Read {
		return false
	}
	if q.SenderContains != "" && !strings.Contains(strings.ToLower(m.Sender), strings.ToLower(q.SenderContains)) {
		return false
	}
	if q.SubjectContains != "" && !strings.Contains(strings.ToLower(m.Subject), strings.ToLower(q.SubjectContains)) {
		return false
	}
	if (q.DateFrom != nil || q.DateTo != nil) && m.Date.IsZero() {
		return false
	}
	if q.DateFrom != nil && m.Date.Before(q.DateFrom.Truncate(time.Second)) {
		return false
	}
	if q.DateTo != nil && m.Date.After(*q.DateTo) {
		return false
	}
	return true
}

func parseSearchResult(raw string) SearchResult {
	var res SearchResult
	if raw == "" {
		return res
	}
	records := strings.Split(raw, RecordSep)
	if strings.HasPrefix(records[0], "META"+FieldSep) {
		meta := strings.Split(records[0], FieldSep)
		if len(meta) == 4 {
			res.Scanned, _ = strconv.Atoi(meta[1])
			res.MailboxSize, _ = strconv.Atoi(meta[2])
			res.Truncated = parseBool(meta[3])
		}
		records = records[1:]
	}
	res.Messages = parseSearchMessages(strings.Join(records, RecordSep))
	return res
}

// GetMessage reads one message. The body is cut at maxBodyRunes so a chat
// host's output limit cannot swallow the note saying so.
func (c *Client) GetMessage(ctx context.Context, messageID string, includeBody bool) (Message, error) {
	return c.getMessage(ctx, messageID, includeBody, true, true)
}

// GetMessageUncut reads one message with its whole body, for the CLI.
func (c *Client) GetMessageUncut(ctx context.Context, messageID string, includeBody bool) (Message, error) {
	return c.getMessage(ctx, messageID, includeBody, false, true)
}

// GetMessageUncutViaMail reads one message through Mail's scripting only, never
// XCOM Broker, with its whole body. Its attachment numbers are Mail's own, the
// ones read_attachment and save_attachment use. It stays behind the XCOM gate
// like every script.
func (c *Client) GetMessageUncutViaMail(ctx context.Context, messageID string, includeBody bool) (Message, error) {
	return c.getMessage(ctx, messageID, includeBody, false, false)
}

func (c *Client) getMessage(ctx context.Context, messageID string, includeBody, cutBody, tryBroker bool) (Message, error) {
	if strings.TrimSpace(messageID) == "" {
		return Message{}, errors.New("message_id is required")
	}
	ref, err := decodeMessageRef(messageID)
	if err != nil {
		return Message{}, err
	}

	// XCOM Broker first, when the index engine can ask it. What the broker
	// says stands unless it is one of the few answers on brokerMayFallBack:
	// no script runs after any other error.
	if r, ok := c.index.(interface {
		Message(ctx context.Context, numericID string, includeBody bool) (Message, error)
	}); ok && tryBroker {
		msg, err := r.Message(ctx, numericPart(messageID), includeBody)
		if err == nil {
			c.mailAttachmentNumbers(ctx, &msg)
			if cutBody {
				msg.Body, msg.BodyCut = capBody(msg.Body)
			}
			return msg, nil
		}
		var stands errBrokerStands
		if errors.As(err, &stands) || !brokerMayFallBack(err) {
			if !errors.As(err, &stands) {
				err = errBrokerStands{err}
			}
			return Message{}, err
		}
		if c.logger != nil {
			c.logger.Info("XCOM Broker could not give the email, reading it through Mail", slog.String("error", err.Error()))
		}
	}

	raw, err := c.runScript(ctx, buildGetMessageScript(ref.NumericID, ref.Account, ref.Mailbox, includeBody))
	if err != nil {
		return Message{}, err
	}
	parts := strings.Split(raw, FieldSep)
	if len(parts) != 12 {
		return Message{}, fmt.Errorf("unexpected get_message payload format")
	}
	messageOutID := parts[0]
	if strings.TrimSpace(ref.Account) != "" {
		messageOutID = encodeMessageRef(ref.Account, parts[7], parts[0])
	}
	body, cut := parts[6], false
	if cutBody {
		body, cut = capBody(body)
	}
	return Message{
		BodyCut:         cut,
		ID:              messageOutID,
		Subject:         parts[1],
		Sender:          parts[2],
		Recipients:      splitNonEmpty(parts[3], ListSep),
		CC:              splitNonEmpty(parts[4], ListSep),
		Date:            parseMailDate(parts[5]),
		Body:            body,
		Mailbox:         parts[7],
		Read:            parseBool(parts[8]),
		Flagged:         parseBool(parts[9]),
		Attachments:     parseAttachmentList(parts[10]),
		MessageIDHeader: strings.Trim(strings.TrimSpace(parts[11]), "<>"),
	}, nil
}

// mailAttachmentNumbers puts Mail's own attachment list in place of the list
// read from the email's source. The attachment commands (and read_attachment
// and save_attachment) count attachments as Mail does, and the email's own
// order can differ, so a number shown to the caller must be Mail's.
//
// An email with no attachment costs nothing here. When Mail cannot be asked (a
// background job that may not drive Mail, or the XCOM gate says no), the
// names stay, every number is 0 and AttachmentsIncomplete is set: the
// attachments can be named but not fetched by number from here.
func (c *Client) mailAttachmentNumbers(ctx context.Context, msg *Message) {
	if len(msg.Attachments) == 0 && !msg.AttachmentsIncomplete {
		return
	}
	viaMail, err := c.getMessage(ctx, msg.ID, false, false, false)
	if err == nil {
		msg.Attachments = viaMail.Attachments
		msg.AttachmentsIncomplete = false
		return
	}
	if c.logger != nil {
		c.logger.Info("Mail could not list the attachments, giving their names only", slog.String("error", err.Error()))
	}
	for i := range msg.Attachments {
		msg.Attachments[i].Number = 0
	}
	msg.AttachmentsIncomplete = true
}

// MessageLink is a message:// link that opens the email in Apple Mail.
func MessageLink(messageIDHeader string) string {
	id := strings.Trim(strings.TrimSpace(messageIDHeader), "<>")
	if id == "" {
		return ""
	}
	const keep = "-._~@!$&'()*+,;=:/"
	var b strings.Builder
	b.WriteString("message://%3C")
	for i := 0; i < len(id); i++ {
		ch := id[i]
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.IndexByte(keep, ch) >= 0 {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	b.WriteString("%3E")
	return b.String()
}

// ErrNeedsIndex is returned for a search the slow Mail engine cannot answer.
var ErrNeedsIndex = errors.New("needs_index: this search needs the fast mail index, which is not available right now. Run `apple-mail doctor` to see why")

// HasIndex says whether the fast index engine is set up.
func (c *Client) HasIndex() bool {
	if c.index == nil {
		return false
	}
	if a, ok := c.index.(interface{ Available() bool }); ok {
		return a.Available() // the XCOM Broker wrapper: only if something is behind it
	}
	return true
}

// Ref turns a bare numeric id into a full reference through the index, so
// Mail is asked in the right mailbox. Full references pass through.
func (c *Client) Ref(ctx context.Context, id string) (string, error) {
	id = strings.TrimSpace(id)
	if strings.HasPrefix(id, messageRefPrefix) {
		return id, nil
	}
	if r, ok := c.index.(interface {
		Ref(context.Context, string) (string, error)
	}); ok {
		return r.Ref(ctx, id)
	}
	return id, nil
}

// Thread lists the messages of id's conversation, oldest first.
func (c *Client) Thread(ctx context.Context, id string) (SearchResult, error) {
	t, ok := c.index.(interface {
		Thread(context.Context, string) (SearchResult, error)
	})
	if !ok {
		return SearchResult{}, ErrNeedsIndex
	}
	return t.Thread(ctx, numericPart(id))
}

// numericPart takes the number from a full reference or a bare id.
func numericPart(id string) string {
	id = strings.TrimSpace(id)
	if i := strings.LastIndex(id, ":"); i >= 0 && strings.HasPrefix(id, messageRefPrefix) {
		return id[i+1:]
	}
	return id
}

// collectSourceAttachments saves every attachment of sourceMessageID into the
// default save folder (Downloads) and appends its path to given, deduplicating
// by path. It also returns the source email (no body), so a caller can name it.
func (c *Client) collectSourceAttachments(ctx context.Context, sourceMessageID string, given []string) ([]string, Message, error) {
	src := strings.TrimSpace(sourceMessageID)
	if src == "" {
		return given, Message{}, nil
	}
	msg, err := c.GetMessageUncutViaMail(ctx, src, false)
	if err != nil {
		return nil, Message{}, err
	}
	out := make([]string, 0, len(given)+len(msg.Attachments))
	seen := map[string]bool{}
	for _, p := range given {
		out = append(out, p)
		seen[p] = true
	}
	for _, att := range msg.Attachments {
		if att.Number < 1 {
			continue
		}
		saved, err := c.SaveAttachment(ctx, src, att.Number)
		if err != nil {
			return nil, Message{}, err
		}
		if !seen[saved.Path] {
			seen[saved.Path] = true
			out = append(out, saved.Path)
		}
	}
	return out, msg, nil
}

// CreateDraft saves a new email unsent in Drafts. With files (input.Attachments)
// it checks each one first (see attach.go) and then asks Mail what the saved
// draft holds. If Mail does not hold every file the draft still exists: the
// result is filled and the error is a *DraftFilesError.
func (c *Client) CreateDraft(ctx context.Context, input ComposeInput) (DraftResult, error) {
	input.Subject = CleanDraftText(input.Subject)
	input.Body = CleanDraftText(input.Body)
	if err := validateComposeInput(input); err != nil {
		return DraftResult{}, err
	}
	warning, err := c.checkDraftRecipients(ctx, append(append([]string{}, input.To...), input.CC...), input.AllowNewRecipients)
	if err != nil {
		return DraftResult{}, err
	}
	paths, _, err := c.collectSourceAttachments(ctx, input.CopyAttachmentsFromMessageID, input.Attachments)
	if err != nil {
		return DraftResult{}, err
	}
	input.Attachments = paths
	return c.createDraftInternal(ctx, "create_draft", input, warning)
}

func (c *Client) createDraftInternal(ctx context.Context, auditAction string, input ComposeInput, warning string) (DraftResult, error) {
	plan, err := c.prepareAttachments(ctx, input.Attachments)
	if err != nil {
		return DraftResult{}, err
	}
	fields := map[string]any{"to": input.To, "cc": input.CC}
	if plan == nil {
		id, err := c.runScriptOnce(ctx, buildDraftScriptWith(input, nil))
		if err != nil {
			if errors.Is(err, ErrMailUnsure) {
				c.audit(auditAction+"_unsure", fields)
			}
			return DraftResult{}, err
		}
		c.audit(auditAction, fields)
		return DraftResult{ID: id, Warning: warning}, nil
	}
	fields["files"] = auditFiles(plan)
	raw, err := c.runScriptOnce(withMinScriptTimeout(ctx, draftScriptTimeout), buildDraftScriptWith(input, plan))
	if err != nil {
		if errors.Is(err, ErrMailUnsure) {
			c.audit(auditAction+"_unsure", fields)
		}
		return DraftResult{}, err
	}
	f := strings.SplitN(raw, FieldSep, 3)
	if len(f) != 3 {
		c.audit(auditAction, fields)
		return DraftResult{}, errors.New("The draft was saved, but Mail's answer could not be read, so its files could not be checked. Open the draft in Mail, check the files and add any that are missing by hand, or delete the draft.")
	}
	res, err := draftOutcome(plan, f[0], f[1], f[2])
	res.Warning = warning
	fields["files_confirmed"] = err == nil
	c.audit(auditAction, fields)
	return res, err
}

// ForwardDraft creates an unsent forward draft in Apple Mail with the original
// message quoted below the optional intro body, and (by default) carries all
// attachments from the original message onto the forward draft.
func (c *Client) ForwardDraft(ctx context.Context, input ForwardInput) (DraftResult, error) {
	if _, err := decodeMessageRef(input.MessageID); err != nil {
		return DraftResult{}, err
	}
	if len(input.To) == 0 {
		return DraftResult{}, errors.New("to is required")
	}
	for _, addr := range append(append([]string{}, input.To...), input.CC...) {
		if strings.TrimSpace(addr) == "" {
			return DraftResult{}, errors.New("email addresses cannot be empty")
		}
		if hasControlChars(addr) {
			return DraftResult{}, fmt.Errorf("invalid email address %q: contains control characters", addr)
		}
		if !emailRegex.MatchString(addr) {
			return DraftResult{}, fmt.Errorf("invalid email address %q", addr)
		}
	}
	if hasControlChars(input.Body) {
		return DraftResult{}, errors.New("body contains control characters")
	}
	warning, err := c.checkDraftRecipients(ctx, append(append([]string{}, input.To...), input.CC...), input.AllowNewRecipients)
	if err != nil {
		return DraftResult{}, err
	}
	orig, err := c.GetMessageUncutViaMail(ctx, input.MessageID, true)
	if err != nil {
		return DraftResult{}, err
	}
	subj := strings.TrimSpace(orig.Subject)
	if subj == "" {
		subj = "Fwd:"
	} else if !strings.HasPrefix(strings.ToLower(subj), "fwd:") && !strings.HasPrefix(strings.ToLower(subj), "fw:") {
		subj = "Fwd: " + subj
	}
	dateStr := ""
	if !orig.Date.IsZero() {
		dateStr = orig.Date.Format("2006-01-02 15:04")
	}
	headerBlock := fmt.Sprintf("---------- Forwarded message ----------\nFrom: %s\nDate: %s\nSubject: %s\nTo: %s\n\n%s",
		orig.Sender, dateStr, orig.Subject, strings.Join(orig.Recipients, ", "), orig.Body)
	intro := strings.TrimSpace(CleanDraftText(input.Body))
	fullBody := headerBlock
	if intro != "" {
		fullBody = intro + "\n\n" + headerBlock
	}
	paths := input.Attachments
	includeAtt := true
	if input.IncludeAttachments != nil {
		includeAtt = *input.IncludeAttachments
	}
	if includeAtt && len(orig.Attachments) > 0 {
		paths, _, err = c.collectSourceAttachments(ctx, input.MessageID, paths)
		if err != nil {
			return DraftResult{}, err
		}
	}
	return c.createDraftInternal(ctx, "forward_draft", ComposeInput{
		To:          input.To,
		CC:          input.CC,
		Subject:     CleanDraftText(subj),
		Body:        CleanDraftText(fullBody),
		Account:     input.Account,
		Attachments: paths,
	}, warning)
}

// ReplyDraft saves a quoted reply inside the message's thread, unsent, in
// Drafts, and says who it is addressed to. Measured on macOS Mail: a scripted
// reply goes to the sender and ignores Reply-To, so a forged Reply-To cannot
// redirect it, but a real one (a mailing list, an event host) is not honoured
// either. When Reply-To is another organisation the result says so.
func (c *Client) ReplyDraft(ctx context.Context, input ReplyInput) (ReplyResult, error) {
	ref, err := decodeMessageRef(input.MessageID)
	if err != nil {
		return ReplyResult{}, err
	}
	if strings.TrimSpace(input.Body) == "" {
		return ReplyResult{}, errors.New("body is required")
	}
	if hasControlChars(input.Body) {
		return ReplyResult{}, errors.New("body contains control characters")
	}
	raw, err := c.runScript(ctx, buildReplyTargetScript(ref.NumericID, ref.Account, ref.Mailbox))
	if err != nil {
		return ReplyResult{}, err
	}
	parts := strings.Split(raw, FieldSep)
	if len(parts) != 2 {
		return ReplyResult{}, errors.New("unexpected reply target format")
	}
	sender, replyTo := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])

	// A reply with files is checked like forward_draft: a planted
	// email can ask for a reply carrying another email's files, and the
	// sender it goes back to is whoever wrote it. The check runs before any
	// file is copied, so a refusal (CLI) leaves nothing behind.
	var fileWarnings []string
	carriesFiles := len(input.Attachments) > 0 || strings.TrimSpace(input.CopyAttachmentsFromMessageID) != ""
	if carriesFiles {
		if sender == "" {
			if !input.AllowNewRecipients {
				return ReplyResult{}, errors.New("nothing was saved: Mail did not say who sent this email, so it could not be checked whether the user has written to them before. A reply with files needs that check")
			}
			fileWarnings = append(fileWarnings, "Mail did not say who sent this email, so it could not be checked whether the user has written to them before: treat the address as new. Tell the user, and ask them to check the To field in Apple Mail before pressing Send.")
		} else {
			w, err := c.checkDraftRecipients(ctx, []string{sender}, input.AllowNewRecipients)
			if err != nil {
				return ReplyResult{}, err
			}
			if w != "" {
				fileWarnings = append(fileWarnings, w)
			}
		}
	}
	paths, src, err := c.collectSourceAttachments(ctx, input.CopyAttachmentsFromMessageID, input.Attachments)
	if err != nil {
		return ReplyResult{}, err
	}
	if strings.TrimSpace(input.CopyAttachmentsFromMessageID) != "" && !sameMessageRef(input.CopyAttachmentsFromMessageID, input.MessageID) {
		fileWarnings = append(fileWarnings, fmt.Sprintf("The files on this reply come from another email: %q from %s, not from the email being answered. Tell the user which files go to %s and which email they come from.", oneLineText(src.Subject), oneLineText(src.Sender), orUnknown(sender)))
	}
	plan, err := c.prepareAttachments(ctx, paths)
	if err != nil {
		return ReplyResult{}, err
	}

	auditFields := map[string]any{"message": ref.NumericID, "mailbox": ref.Mailbox, "sender": sender}
	runCtx := ctx
	if plan != nil {
		runCtx = withMinScriptTimeout(ctx, draftScriptTimeout)
		auditFields["files"] = auditFiles(plan)
	}
	raw, err = c.runScriptOnce(runCtx, buildReplyDraftScriptWith(ref.NumericID, ref.Account, ref.Mailbox, CleanDraftText(input.Body), plan))
	if err != nil {
		if errors.Is(err, ErrMailUnsure) {
			c.audit("reply_draft_unsure", auditFields)
		}
		return ReplyResult{}, err
	}
	var filesErr error
	var held []DraftFile
	if plan != nil {
		f := strings.SplitN(raw, FieldSep, 4)
		if len(f) != 4 {
			auditFields["to"] = []string(nil)
			c.audit("reply_draft", auditFields)
			return ReplyResult{Sender: sender}, errors.New("The draft was saved, but Mail's answer could not be read, so its files could not be checked. Open the draft in Mail, check the files and add any that are missing by hand, or delete the draft.")
		}
		raw = f[0]
		var res DraftResult
		res, filesErr = draftOutcome(plan, f[1], f[2], f[3])
		held = res.Attached
		auditFields["files_confirmed"] = filesErr == nil
	}
	res := ReplyResult{Recipients: splitNonEmpty(raw, ListSep), Sender: sender, Attached: held}
	switch {
	case len(res.Recipients) == 0:
		res.Warning = "Mail did not report a recipient. Tell the user to check the To field before sending."
	default:
		for _, r := range res.Recipients {
			if !strings.EqualFold(strings.TrimSpace(r), sender) {
				res.Warning = "This draft is addressed to someone other than the sender. Tell the user exactly who it goes to."
			}
		}
	}
	if res.Warning == "" && replyTo != "" && !sameOrganisation(sender, replyTo) {
		res.Warning = fmt.Sprintf("The draft goes to the sender, %s, but this email asks for replies to go to %s. Tell the user both addresses. This is common in mailing lists and also in scams. If the second address is right the user can change the To field in Apple Mail before sending.", sender, replyTo)
	}
	if len(fileWarnings) > 0 {
		if res.Warning != "" {
			fileWarnings = append(fileWarnings, res.Warning)
		}
		res.Warning = strings.Join(fileWarnings, " ")
	}
	auditFields["to"] = res.Recipients
	c.audit("reply_draft", auditFields)
	return res, filesErr
}

// sameMessageRef says whether two message references name the same email.
func sameMessageRef(a, b string) bool {
	ra, errA := decodeMessageRef(a)
	rb, errB := decodeMessageRef(b)
	if errA != nil || errB != nil {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	return ra.NumericID == rb.NumericID && ra.Account == rb.Account && ra.Mailbox == rb.Mailbox
}

// oneLineText keeps a header on one short line for a warning.
func oneLineText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 120 {
		s = string(r[:120]) + "…"
	}
	if s == "" {
		return "(none)"
	}
	return s
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "the sender"
	}
	return s
}

// MoveMessage files one message into another mailbox of its own account.
// Trash, junk, deleted-items, sent, drafts and outbox mailboxes are refused.
func (c *Client) MoveMessage(ctx context.Context, messageID, targetMailbox string) error {
	ref, err := decodeMessageRef(messageID)
	if err != nil {
		return err
	}
	target := strings.TrimSpace(targetMailbox)
	if target == "" {
		return errors.New("target_mailbox is required")
	}
	if hasControlChars(target) {
		return errors.New("target_mailbox contains control characters")
	}
	if isProtectedMailbox(target) || isOutgoingMailbox(target) {
		return fmt.Errorf("moving to %q is not allowed: this tool never moves mail into trash, junk, sent, drafts or outbox folders", target)
	}
	if _, err = c.runScriptOnce(ctx, buildMoveMessageScript(ref.NumericID, ref.Account, ref.Mailbox, target)); err != nil {
		if errors.Is(err, ErrMailUnsure) {
			c.audit("move_message_unsure", map[string]any{"message": ref.NumericID, "from": ref.Mailbox, "to": target})
		}
		return err
	}
	c.audit("move_message", map[string]any{"message": ref.NumericID, "from": ref.Mailbox, "to": target})
	return nil
}

// MarkMessage marks one message read or unread in Apple Mail.
func (c *Client) MarkMessage(ctx context.Context, messageID string, read bool) error {
	ref, err := decodeMessageRef(messageID)
	if err != nil {
		return err
	}
	if read {
		// A sign-in, code or bank alert marked read is mail hidden from the
		// user, so the user does that in Mail themselves.
		msg, err := c.GetMessageUncutViaMail(ctx, messageID, false)
		if err != nil {
			return err
		}
		if looksLikeSecurityNotice(msg.Subject, msg.Sender) {
			return errors.New("nothing was changed: this email looks like a security notice (a sign-in, a code, a password or a bank alert). Tell the user; they mark it read in Apple Mail themselves")
		}
	}
	if _, err = c.runScriptOnce(ctx, buildMarkMessageScript(ref.NumericID, ref.Account, ref.Mailbox, read)); err != nil {
		if errors.Is(err, ErrMailUnsure) {
			c.audit("mark_message_unsure", map[string]any{"message": ref.NumericID, "mailbox": ref.Mailbox, "read": read})
		}
		return err
	}
	c.audit("mark_message", map[string]any{"message": ref.NumericID, "mailbox": ref.Mailbox, "read": read})
	return nil
}

// CopyToClipboard writes plain text into the macOS pasteboard via /usr/bin/pbcopy.
// It returns the text exactly as copied, so the caller can show it.
func (c *Client) CopyToClipboard(ctx context.Context, text string) (string, error) {
	if err := c.allowed(ctx); err != nil {
		return "", err
	}
	cleaned := CleanDraftText(text)
	if strings.TrimSpace(cleaned) == "" {
		return "", errors.New("text is required")
	}
	if hasControlChars(cleaned) {
		return "", errors.New("text contains control characters")
	}
	if _, err := c.commands.Run(ctx, []byte(cleaned), "/usr/bin/pbcopy"); err != nil {
		return "", fmt.Errorf("could not copy to clipboard: %w", err)
	}
	c.audit("copy_to_clipboard", map[string]any{"characters": len([]rune(cleaned))})
	return cleaned, nil
}

// protectedMailboxWords are lower-case fragments of trash, junk and
// deleted-items mailbox names in the languages the product serves
// (English, French, Slovak, German, Portuguese). A match anywhere in the
// target name refuses the move.
var protectedMailboxWords = []string{
	"trash", "deleted", "junk", "spam",
	"corbeille", "supprim", "indésirable", "indesirable", "pourriel",
	"kôš", "odstránen", "odstranen", "vymazan", "nevyžiadan", "nevyziadan",
	"papierkorb", "gelöscht", "geloscht",
	"lixo", "lixeira", "eliminad", "apagad", "excluíd", "excluid", "reciclagem",
}

// protectedMailboxNames are short names refused only on an exact match, so a
// folder such as "Cabinet" or "Kostol" is still allowed.
var protectedMailboxNames = []string{"bin", "kos", "koš"}

// draftAndOutboxNames are lower-case, accent-free names of drafts and outbox
// folders in English, French, Slovak, German and Portuguese.
var draftAndOutboxNames = map[string]bool{
	"draft": true, "drafts": true,
	"brouillon": true, "brouillons": true,
	"koncept": true, "koncepty": true, "rozpisane": true, "rozpisane spravy": true,
	"entwurf": true, "entwurfe": true,
	"rascunho": true, "rascunhos": true,
	"outbox":        true,
	"boite d'envoi": true, "boite denvoi": true, "boite d’envoi": true,
	"na odoslanie": true, "odosielane": true,
	"postausgang":    true,
	"caixa de saida": true, "a enviar": true,
}

func isProtectedMailbox(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	for _, exact := range protectedMailboxNames {
		if n == exact {
			return true
		}
	}
	for _, w := range protectedMailboxWords {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

// isOutgoingMailbox refuses moves into sent, drafts or outbox folders so an
// incoming message cannot be moved into a sent folder to launder its recipients
// onto the known-recipient list.
func isOutgoingMailbox(name string) bool {
	trimmed := strings.TrimSpace(name)
	leaf := trimmed
	if i := strings.LastIndex(trimmed, "/"); i >= 0 {
		leaf = trimmed[i+1:]
	}
	for _, cand := range []string{foldText(trimmed), foldText(leaf)} {
		if sentMailboxNames[cand] || draftAndOutboxNames[cand] {
			return true
		}
	}
	return false
}

// sameOrganisation compares registered domains using the public suffix list, so
// mail.brand.com matches brand.com but evil.co.uk does not match bank.co.uk.
// Anything it cannot parse counts as different.
func sameOrganisation(a, b string) bool {
	if strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) {
		return true
	}
	da, errA := publicsuffix.EffectiveTLDPlusOne(emailDomain(a))
	db, errB := publicsuffix.EffectiveTLDPlusOne(emailDomain(b))
	return errA == nil && errB == nil && strings.EqualFold(da, db)
}

func emailDomain(addr string) string {
	if i := strings.LastIndex(addr, "@"); i >= 0 {
		return strings.ToLower(strings.TrimSpace(addr[i+1:]))
	}
	return ""
}

// capBody keeps a message inside Jan's tool output limit, so the note saying it
// was cut is not itself cut off.
func capBody(body string) (string, bool) {
	r := []rune(body)
	if len(r) <= maxBodyRunes {
		return body, false
	}
	return string(r[:maxBodyRunes]), true
}

func encodeMessageRef(account, mailbox, numericID string) string {
	account = strings.TrimSpace(account)
	mailbox = strings.TrimSpace(mailbox)
	numericID = strings.TrimSpace(numericID)
	if account == "" || mailbox == "" || numericID == "" {
		return numericID
	}
	return messageRefPrefix + url.QueryEscape(account) + ":" + url.QueryEscape(mailbox) + ":" + numericID
}

func decodeMessageRef(value string) (messageRef, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return messageRef{}, errors.New("message_id is required")
	}
	if strings.HasPrefix(value, messageRefPrefix) {
		parts := strings.SplitN(strings.TrimPrefix(value, messageRefPrefix), ":", 3)
		if len(parts) != 3 {
			return messageRef{}, fmt.Errorf("invalid message_id %q", value)
		}
		account, err := url.QueryUnescape(parts[0])
		if err != nil {
			return messageRef{}, fmt.Errorf("invalid message_id account component: %w", err)
		}
		mailbox, err := url.QueryUnescape(parts[1])
		if err != nil {
			return messageRef{}, fmt.Errorf("invalid message_id mailbox component: %w", err)
		}
		numericID := strings.TrimSpace(parts[2])
		if _, err := strconv.Atoi(numericID); err != nil {
			return messageRef{}, errors.New("message_id must contain a numeric id")
		}
		return messageRef{Account: account, Mailbox: mailbox, NumericID: numericID}, nil
	}
	if _, err := strconv.Atoi(value); err != nil {
		return messageRef{}, errors.New("message_id must be an integer string")
	}
	return messageRef{NumericID: value}, nil
}

func (c *Client) GetUnreadCount(ctx context.Context, account string) (UnreadCounts, error) {
	raw, err := c.runScript(ctx, buildUnreadCountScript(account))
	if err != nil {
		return UnreadCounts{}, err
	}
	if raw == "" {
		return UnreadCounts{Account: account, Mailboxes: nil}, nil
	}
	rows := strings.Split(raw, RecordSep)
	if len(rows) == 0 {
		return UnreadCounts{Account: account, Mailboxes: nil}, nil
	}
	total, _ := strconv.Atoi(rows[0])
	counts := make([]MailboxCount, 0, len(rows)-1)
	for _, row := range rows[1:] {
		parts := strings.Split(row, FieldSep)
		if len(parts) != 3 {
			continue
		}
		unread, _ := strconv.Atoi(parts[2])
		counts = append(counts, MailboxCount{Account: parts[0], Mailbox: parts[1], Unread: unread})
	}
	return UnreadCounts{Account: account, Total: total, Mailboxes: counts}, nil
}

func (c *Client) runScript(ctx context.Context, script string) (string, error) {
	return c.run(ctx, script, true)
}

// runScriptOnce never retries. Every script that changes Mail uses it.
func (c *Client) runScriptOnce(ctx context.Context, script string) (string, error) {
	return c.run(ctx, script, false)
}

func (c *Client) run(ctx context.Context, script string, retryOnTimeout bool) (string, error) {
	deadline := time.Now().Add(c.waitBudget)
	for attempt := 1; ; attempt++ {
		if err := c.waitForMail(ctx, deadline); err != nil {
			return "", err
		}
		out, err := c.runner.Run(ctx, script)
		if err == nil {
			return out, nil
		}
		if isTimeoutErr(err) {
			if !retryOnTimeout {
				// A write that timed out may still have happened, so it is
				// never repeated here: a repeat could make a second draft.
				return "", ErrMailUnsure
			}
			if attempt == 1 || time.Now().Before(deadline) {
				c.logger.Warn("mail busy, reading again", slog.Int("attempt", attempt))
				continue
			}
			return "", ErrMailBusy
		}
		var execErr *ExecError
		if errors.As(err, &execErr) {
			c.logger.Error("apple script execution failed",
				slog.Int("exit_code", execErr.ExitCode),
				slog.String("stderr", execErr.Stderr),
			)
		}
		return "", err
	}
}

// waitForMail holds until Mail answers a tiny script, because Mail stops
// answering scripts for a minute or more while it syncs. Nothing has been
// changed yet at this point, so waiting here is always safe.
func (c *Client) waitForMail(ctx context.Context, deadline time.Time) error {
	if c.waitBudget <= 0 {
		return nil
	}
	delay := 2 * time.Second
	for {
		_, err := c.runner.Run(ctx, mailProbeScript)
		if err == nil || !isTimeoutErr(err) {
			return nil // any other problem surfaces on the real script
		}
		if time.Now().Add(delay).After(deadline) {
			return ErrMailBusy
		}
		c.logger.Warn("mail busy, waiting", slog.Duration("next_try", delay))
		if err := c.sleep(ctx, delay); err != nil {
			return err
		}
		if delay *= 2; delay > 15*time.Second {
			delay = 15 * time.Second
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func isTimeoutErr(err error) bool {
	if err == nil || IsGateError(err) {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "timeout") || strings.Contains(text, "timed out") || strings.Contains(text, "-1712")
}

func splitNonEmpty(s, sep string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	items := strings.Split(s, sep)
	out := make([]string, 0, len(items))
	for _, it := range items {
		it = strings.TrimSpace(it)
		if it == "" {
			continue
		}
		out = append(out, it)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// parseMailDate reads the "Y-M-D-S" stamp the scripts return (local time,
// S = seconds since midnight). A plain integer is still read as Unix seconds.
func parseMailDate(s string) time.Time {
	s = strings.TrimSpace(s)
	parts := strings.Split(s, "-")
	if len(parts) == 4 {
		n := make([]int, 4)
		for i, p := range parts {
			v, err := strconv.Atoi(p)
			if err != nil {
				return time.Time{}
			}
			n[i] = v
		}
		if n[0] < 1900 || n[1] < 1 || n[1] > 12 || n[2] < 1 || n[2] > 31 || n[3] < 0 || n[3] > 86400 {
			return time.Time{}
		}
		return time.Date(n[0], time.Month(n[1]), n[2], 0, 0, 0, 0, time.Local).Add(time.Duration(n[3]) * time.Second).UTC()
	}
	return parseUnix(s)
}

func parseUnix(s string) time.Time {
	sec, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

func parseBool(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	return s == "true" || s == "yes" || s == "1"
}

func parseSearchMessages(raw string) []MessageSummary {
	if raw == "" {
		return nil
	}
	rows := strings.Split(raw, RecordSep)
	msgs := make([]MessageSummary, 0, len(rows))
	for _, row := range rows {
		parts := strings.Split(row, FieldSep)
		if len(parts) != 6 {
			continue
		}
		msgs = append(msgs, MessageSummary{
			ID:      parts[0],
			Subject: parts[1],
			Sender:  parts[2],
			Date:    parseMailDate(parts[3]),
			Read:    parseBool(parts[4]),
			Mailbox: parts[5],
		})
	}
	return msgs
}

func filterMessagesByDate(msgs []MessageSummary, from, to *time.Time) []MessageSummary {
	if from == nil && to == nil {
		return msgs
	}
	out := make([]MessageSummary, 0, len(msgs))
	for _, msg := range msgs {
		if msg.Date.IsZero() {
			continue
		}
		if from != nil && msg.Date.Before(*from) {
			continue
		}
		if to != nil && msg.Date.After(*to) {
			continue
		}
		out = append(out, msg)
	}
	return out
}

func isDateSentQueryError(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "date sent")
}

func validateComposeInput(input ComposeInput) error {
	if len(input.To) == 0 {
		return errors.New("to is required")
	}
	if strings.TrimSpace(input.Subject) == "" {
		return errors.New("subject is required")
	}
	if input.Body == "" {
		return errors.New("body is required")
	}
	for _, addr := range append(append([]string{}, input.To...), input.CC...) {
		if strings.TrimSpace(addr) == "" {
			return errors.New("email addresses cannot be empty")
		}
		if hasControlChars(addr) {
			return fmt.Errorf("invalid email address %q: contains control characters", addr)
		}
		if !emailRegex.MatchString(addr) {
			return fmt.Errorf("invalid email address %q", addr)
		}
	}
	if hasControlChars(input.Subject) || hasControlChars(input.Body) {
		return errors.New("subject/body contain control characters")
	}
	return nil
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			if r == '\n' || r == '\r' || r == '\t' {
				continue
			}
			return true
		}
	}
	return false
}
