package mail

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	netmail "net/mail"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// Batch actions (0.11.0): trash, file, mark and restore many emails of one
// inbox at once. Three things hold for every batch:
//
//  1. The owner says yes in a window this tool opens itself (see
//     OsaBatchConfirm). No flag, file, environment variable or caller can say
//     yes for them: there is no way to run a batch without that window.
//  2. Run selects the emails again with the same rules and refuses when the
//     set differs from what was proposed.
//  3. Nothing is ever erased. Trash means the account's own Trash folder, and
//     the only thing this tool takes out of Trash is what it put there.
//
// What a batch may hold is an allow list, not a block list: only mail of one
// account's inbox, not flagged. For Trash also: older than 48 hours, not a
// security notice, from a sender the owner never wrote to and whose mail
// carries a newsletter marker. Move and mark are reversible and take any
// unflagged inbox mail (moving mail into a folder needs no sender rules; the
// owner's yes in the window is the control).

// BatchChannel is the XCOM channel whose switch every batch call asks.
const BatchChannel = "mail.apple-batch"

const (
	batchMaxItems     = 500 // emails in one batch
	batchMaxPerDay    = 2000
	batchMaxSenders   = 20
	batchMinAge       = 48 * time.Hour
	batchProposalLife = 15 * time.Minute
	batchPage         = 50 // the broker's rows per search
	batchChunk        = 25 // emails per script
	batchRestoreChunk = 10
	batchSampleSize   = 10
	batchKeptShown    = 50

	// After a no the window is not shown again for a while, and it is shown
	// only so often: a caller cannot wear the owner down.
	batchQuietAfterNo   = 10 * time.Minute
	batchWindowsPerHour = 6

	// The sent-mail proof first looks at the last four months only: a search
	// of a whole All Mail folder for one sender can outlast the broker's time
	// limit (seen on a real Mac, 2026-11-27).
	batchProofWindow = 120 * 24 * time.Hour
)

// BatchAction is what a batch does to each email.
type BatchAction string

const (
	BatchTrash   BatchAction = "trash"
	BatchMove    BatchAction = "move"
	BatchRead    BatchAction = "read"
	BatchUnread  BatchAction = "unread"
	BatchRestore BatchAction = "restore"

	// batchLook is the first pass of a run: it finds every email and reads
	// its Message-ID, and changes nothing.
	batchLook BatchAction = "look"
)

// How an account's inbox is read (BatchProposal.Path).
const (
	batchPathInbox = "inbox"
	batchPathLabel = "label"
)

// The first line of two scripts that are not about emails, so that a test (and
// a reader of the log of scripts) can tell them.
const (
	inboxListMarker    = "-- apple-mail: list the ids of the inbox"
	createFolderMarker = "-- apple-mail: make the new folder"
)

// BatchRefusal is a no with a reason the caller can pass on. Nothing was
// changed when it is returned.
type BatchRefusal struct{ Msg string }

func (e BatchRefusal) Error() string { return e.Msg }

func refuse(format string, a ...any) error { return BatchRefusal{fmt.Sprintf(format, a...)} }

// BatchItem is one email of a batch. ID is Mail's own number.
type BatchItem struct {
	ID        string    `json:"id"`
	Date      time.Time `json:"date"`
	From      string    `json:"from"`
	Subject   string    `json:"subject"`
	MessageID string    `json:"message_id,omitempty"`
	Status    string    `json:"status,omitempty"` // done, missing, failed, unsure, not_run

	ref string // the full reference, for reading its source
}

// BatchKept is an email that matched but may not be in the batch.
type BatchKept struct {
	BatchItem
	Reason string `json:"reason"`
}

// BatchSender counts the emails of one sender in a batch.
type BatchSender struct {
	From  string `json:"from"`
	Count int    `json:"count"`
}

// BatchProposal is a batch that was selected and not yet run.
type BatchProposal struct {
	ID        string      `json:"id"`
	Action    BatchAction `json:"action"`
	Account   string      `json:"account"`
	Target    string      `json:"to,omitempty"`
	Create    bool        `json:"create,omitempty"`     // the caller asked to create the folder if it is missing
	NewFolder bool        `json:"new_folder,omitempty"` // it is missing now: the run creates it
	// Path is how this account's inbox is read: the inbox path (the index
	// lists the INBOX folder) or the label path (Gmail: the index lists All
	// Mail and Mail's own list of the inbox decides). Run decides it again
	// and refuses a different answer.
	Path      string        `json:"path,omitempty"`
	Filter    string        `json:"filter,omitempty"`
	RestoreOf string        `json:"restore_of,omitempty"`
	Created   time.Time     `json:"created"`
	Expires   time.Time     `json:"expires"`
	Count     int           `json:"count"`
	More      bool          `json:"more"`
	Max       int           `json:"max,omitempty"`
	Senders   []BatchSender `json:"senders"`
	Sample    []BatchItem   `json:"sample"`
	Kept      []BatchKept   `json:"kept_back"`
	KeptCount int           `json:"kept_back_count"`
	// ArchivedCount is, on the label path (Gmail), how many emails of that
	// account's All Mail match but are not in its inbox. They are not touched
	// and are not "kept back": kept_back holds only emails that were in the inbox.
	ArchivedCount int         `json:"archived_not_touched,omitempty"`
	Items         []BatchItem `json:"items"`
}

// BatchRecord is one line of the batch log: a batch the owner confirmed.
type BatchRecord struct {
	ID        string      `json:"id"`
	Time      time.Time   `json:"time"`
	State     string      `json:"state"` // started, finished
	Action    BatchAction `json:"action"`
	Account   string      `json:"account"`
	Target    string      `json:"to,omitempty"`
	NewFolder bool        `json:"new_folder,omitempty"` // the run was to create the folder first
	// FolderResult is what the run's folder step did: created, existed,
	// failed or unsure. Empty when no folder was to be made.
	FolderResult string `json:"folder_result,omitempty"`
	Path         string `json:"path,omitempty"`
	// ArchivedCount: see BatchProposal.
	ArchivedCount int         `json:"archived_not_touched,omitempty"`
	Filter        string      `json:"filter,omitempty"`
	RestoreOf     string      `json:"restore_of,omitempty"`
	Count         int         `json:"count"`
	Done          int         `json:"done"`
	Missing       int         `json:"missing"`
	Failed        int         `json:"failed"`
	Unsure        bool        `json:"unsure"`
	Items         []BatchItem `json:"items"`
}

// BatchDialog is what the confirmation window shows.
type BatchDialog struct {
	Title  string
	Text   string
	Button string
}

// BatchMail is what a batch needs from the mail client.
type BatchMail interface {
	SearchMessages(ctx context.Context, q SearchQuery) (SearchResult, error)
	GetMessageUncut(ctx context.Context, messageID string, includeBody bool) (Message, error)
	ListMailboxes(ctx context.Context, account string) ([]Mailbox, error)
	IndexMailboxes(ctx context.Context) ([]Mailbox, error)
	RunBatchScript(ctx context.Context, script string) (string, error)
	NoteBatch(action string, fields map[string]any)
}

// Batcher proposes, runs and logs batches.
type Batcher struct {
	Mail     BatchMail
	Accounts func(context.Context) ([]AccountInfo, error)
	// Gate is the XCOM check of BatchChannel: nil means yes.
	Gate func(context.Context) error
	// Confirm opens the window and says whether the owner pressed the button.
	Confirm func(context.Context, BatchDialog) (bool, error)
	// Dir holds the proposals and the log.
	Dir string
	Now func() time.Time
}

// RunBatchScript runs one batch script once. A script that timed out is never
// repeated: it may have moved some of its emails.
func (c *Client) RunBatchScript(ctx context.Context, script string) (string, error) {
	return c.runScriptOnce(ctx, script)
}

// NoteBatch writes one line about a batch into the action log.
func (c *Client) NoteBatch(action string, fields map[string]any) { c.audit(action, fields) }

// ---- selection

type batchSelection struct {
	account   string
	target    string
	newFolder bool // target does not exist yet and the run creates it
	path      string
	archived  int // label path: matching emails that are not in the inbox
	items     []BatchItem
	kept      []BatchKept
	more      bool
}

func (b *Batcher) account(ctx context.Context, name string) (AccountInfo, map[string]bool, []AccountInfo, error) {
	fail := func(err error) (AccountInfo, map[string]bool, []AccountInfo, error) {
		return AccountInfo{}, nil, nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return fail(refuse("a batch needs one account by name. Run `apple-mail accounts`."))
	}
	accounts, err := b.Accounts(ctx)
	if err != nil {
		return fail(err)
	}
	own := map[string]bool{}
	var found *AccountInfo
	for i, a := range accounts {
		for _, addr := range a.Addresses {
			own[strings.ToLower(strings.TrimSpace(addr))] = true
		}
		if strings.EqualFold(a.Name, name) && !strings.EqualFold(a.Name, LocalAccount) {
			found = &accounts[i]
		}
	}
	if found == nil {
		return fail(refuse("no account is named %q. Run `apple-mail accounts`.", name))
	}
	if !found.Enabled {
		return fail(refuse("the account %s is switched off in Mail", found.Name))
	}
	return *found, own, accounts, nil
}

// gmailPrefixes are the folders a Gmail account keeps its system labels under,
// as the index names them (one spelling per Mail language setting).
var gmailPrefixes = []string{"[gmail]/", "[google mail]/"}

// underGmailPrefix says whether an index folder path is under one of them, and
// gives the rest of the path.
func underGmailPrefix(name string) (string, bool) {
	for _, p := range gmailPrefixes {
		if len(name) > len(p) && strings.EqualFold(name[:len(p)], p) {
			return name[len(p):], true
		}
	}
	return "", false
}

// inboxPath says how the inbox of an account is read (SEC ruling 2026-11-29,
// C1). It depends on the shape of the account and on nothing else: an account
// with folders under [Gmail]/ or [Google Mail]/ is a Gmail account, and then it
// needs exactly one All Mail folder there (the index lists every message once,
// in All Mail; the inbox is a label that only Mail's own list knows). Any other
// account, with whatever folder names, reads its INBOX folder as before.
//
// The shape is all this tool can see: it cannot tell a Google account from an
// account that holds an imported [Gmail]/ folder. Such a non-Google account is
// put on the label path too, where it selects nothing (an imported All Mail
// holds no inbox mail) or refuses (an imported folder with no All Mail). Both
// fail closed; neither moves mail (review D4).
func (b *Batcher) inboxPath(ctx context.Context, acct AccountInfo) (path, allMail string, err error) {
	boxes, err := b.Mail.IndexMailboxes(ctx)
	if err != nil {
		return "", "", refuse("the mail index could not list its folders (%s), so this tool cannot tell how the inbox of %s is read. Nothing was done.", firstLine(err.Error()), acct.Name)
	}
	gmail := false
	seen := map[string]bool{}
	var found []string
	for _, mb := range boxes {
		if !strings.EqualFold(mb.Account, acct.Name) {
			continue
		}
		rest, ok := underGmailPrefix(mb.Name)
		if !ok {
			continue
		}
		gmail = true
		if !strings.Contains(rest, "/") && isAllMail(rest) && !seen[mb.Name] {
			seen[mb.Name] = true
			found = append(found, mb.Name)
		}
	}
	if !gmail {
		return batchPathInbox, "", nil
	}
	if len(found) != 1 {
		return "", "", refuse("the account %s looks like a Gmail account (it has folders under [Gmail]/), but this tool needs exactly one All Mail folder there to read its inbox, and it found %d. Nothing was done.", acct.Name, len(found))
	}
	return batchPathLabel, found[0], nil
}

func normPath(p string) string {
	if p == "" {
		return batchPathInbox
	}
	return p
}

var positiveInt = regexp.MustCompile(`\A[1-9][0-9]{0,17}\z`)

// parseInboxIDs reads Mail's list of the ids in an inbox: whole positive
// numbers, comma between, nothing else. Anything else is an error; an empty
// list is an empty set, which selects nothing (SEC ruling C3).
func parseInboxIDs(raw string) (map[string]bool, error) {
	set := map[string]bool{}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return set, nil
	}
	for _, part := range strings.Split(raw, ",") {
		if !positiveInt.MatchString(part) {
			return nil, errors.New("the list has an entry that is not an email number")
		}
		set[part] = true
	}
	return set, nil
}

// inboxIDs asks Mail itself which emails are in the inbox of an account. It is
// the fence of the label path: it fails closed, so every error here is a
// refusal and no caller can read "could not list" as "all of them".
func (b *Batcher) inboxIDs(ctx context.Context, account string) (map[string]bool, error) {
	script, err := buildInboxListScript(account)
	if err != nil {
		return nil, refuse("the inbox list of %s could not be asked for (%s). Nothing was done.", account, err.Error())
	}
	if err := b.Gate(ctx); err != nil {
		return nil, err
	}
	raw, err := b.Mail.RunBatchScript(withMinScriptTimeout(ctx, 3*time.Minute), script)
	if err != nil {
		if IsGateError(err) {
			return nil, err
		}
		return nil, refuse("Mail's own list of what is in the inbox of %s could not be read (%s), so this tool cannot tell what is in the inbox. Nothing was done.", account, firstLine(err.Error()))
	}
	set, err := parseInboxIDs(raw)
	if err != nil {
		return nil, refuse("Mail's own list of what is in the inbox of %s could not be understood (%s), so this tool cannot tell what is in the inbox. Nothing was done.", account, err.Error())
	}
	return set, nil
}

func isSentMailbox(name string) bool {
	return sentMailboxNames[foldText(strings.TrimSpace(name))] || sentMailboxNames[foldText(leafName(name))]
}

// sentFolders names the folders asked for sent mail (every Sent folder, and
// every All Mail folder), by their whole path, once each. Every account that is switched on must have one this tool can name:
// without it nobody can tell whom the owner has written to, so there is no
// batch at all. The names come from the index itself, the same
// list a search is scoped with, so a scoped search cannot silently pick
// nothing.
func (b *Batcher) sentFolders(ctx context.Context, accounts []AccountInfo) ([]string, error) {
	boxes, err := b.Mail.IndexMailboxes(ctx)
	if err != nil {
		return nil, refuse("the mail index could not list its folders (%s), so this tool cannot tell whom you have written to. Nothing was done.", firstLine(err.Error()))
	}
	has := map[string]bool{}
	seen := map[string]bool{}
	mine := map[string][]string{} // account -> the folders asked for its sent mail
	var out []string
	for _, mb := range boxes {
		sent := isSentMailbox(mb.Name)
		// A Gmail account keeps every message once, in All Mail: its Sent Mail
		// folder is a label and holds no message of its own in Mail's index
		// (seen on a real Mac, 2026-11-27). So All Mail is asked as well. It
		// also holds incoming mail; a hit there for an address among the
		// recipients errs towards "written to".
		if !sent && !isAllMail(leafName(mb.Name)) {
			continue
		}
		if sent {
			has[foldText(mb.Account)] = true
		}
		mine[foldText(mb.Account)] = append(mine[foldText(mb.Account)], mb.Name)
		if key := foldText(mb.Name); !seen[key] {
			seen[key] = true
			out = append(out, mb.Name)
		}
	}
	for _, a := range accounts {
		if !a.Enabled || strings.EqualFold(a.Name, LocalAccount) {
			continue
		}
		if !has[foldText(a.Name)] {
			return nil, refuse("the account %s has no Sent folder this tool can name, so it cannot tell whom you have written to. Nothing was done.", a.Name)
		}
		if err := b.sentMailIsThere(ctx, a, mine[foldText(a.Name)]); err != nil {
			return nil, err
		}
	}
	sort.Strings(out)
	return out, nil
}

// sentMailIsThere proves, for one account, that the folders asked for sent
// mail really hold the mail the owner sent. A folder can be named Sent and be
// empty in the index while the mail sits somewhere else; then every sender
// would pass as a stranger without a sign. So: mail from one of the account's
// own addresses must be found in those folders, or nowhere in the account at
// all (an account nobody has sent from). Found elsewhere only, or not
// checkable: no batch.
func (b *Batcher) sentMailIsThere(ctx context.Context, a AccountInfo, folders []string) error {
	ask := func(q SearchQuery) (bool, error) {
		q.Account, q.Limit = a.Name, 1
		res, err := b.Mail.SearchMessages(ctx, q)
		if err != nil {
			return false, err
		}
		if res.Engine != "index" || res.Fallback {
			return false, errors.New("the mail index is not available")
		}
		return len(res.Messages) > 0 || res.More, nil
	}
	cannot := func(err error) error {
		if IsGateError(err) {
			return err
		}
		return refuse("this tool could not check where the account %s keeps the mail you sent (%s), so it cannot tell whom you have written to. Nothing was done.", a.Name, firstLine(err.Error()))
	}
	var own []string
	for _, addr := range a.Addresses {
		if addr = strings.ToLower(strings.TrimSpace(addr)); emailRegex.MatchString(addr) {
			own = append(own, addr)
		}
	}
	if len(own) == 0 {
		// Nothing to look for means nothing was proven.
		return refuse("the account %s lists no address of its own, so this tool cannot check where it keeps the mail you sent. Nothing was done.", a.Name)
	}
	inFolders := func(since *time.Time) (bool, error) {
		for _, addr := range own {
			for _, folder := range folders {
				found, err := ask(SearchQuery{SenderContains: addr, Mailbox: folder, MailboxExact: true, DateFrom: since})
				if err != nil || found {
					return found, err
				}
			}
		}
		return false, nil
	}
	// The last four months first: quick, and enough for an account in use. A
	// failure here is not final; the whole folders are asked next.
	since := b.Now().Add(-batchProofWindow)
	if found, err := inFolders(&since); err == nil && found {
		return nil
	}
	found, err := inFolders(nil)
	if err != nil {
		return cannot(err)
	}
	if found {
		return nil
	}
	for _, addr := range own {
		found, err := ask(SearchQuery{SenderContains: addr})
		if err != nil {
			return cannot(err)
		}
		if found {
			return refuse("the account %s keeps the mail you sent in a folder this tool does not look in, so it cannot tell whom you have written to. Nothing was done.", a.Name)
		}
	}
	return nil
}

// hasAnyControl is stricter than hasControlChars: a line break or a tab in an
// account name, a folder name or a Message-ID is refused too.
func hasAnyControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || r == 0x2028 || r == 0x2029 {
			return true
		}
	}
	return false
}

func leafName(name string) string {
	name = strings.TrimSpace(name)
	if i := strings.LastIndex(name, "/"); i >= 0 {
		return name[i+1:]
	}
	return name
}

// trashWords are folded fragments of Trash folder names; trashExact are whole
// names. Junk and spam are not Trash.
var (
	trashWords = []string{"trash", "deleted", "corbeille", "supprim", "odstranen", "vymazan", "papierkorb", "geloscht", "lixo", "lixeira", "eliminad", "apagad", "excluid", "reciclagem"}
	trashExact = map[string]bool{"bin": true, "kos": true}
	trashUsual = map[string]bool{"trash": true, "deleted messages": true, "deleted items": true, "bin": true, "lixo": true, "papierkorb": true, "corbeille": true}
)

// junkWords are folded fragments of junk and spam folder names. A folder with
// one of them is never Trash, whatever else its name holds ("Lixo eletrónico"
// is Portuguese for junk).
var junkWords = []string{"junk", "spam", "lixo eletr", "lixo electr", "indesejad", "indesirable", "pourriel", "nevyziadan", "werbung", "unerwunscht"}

// isJunkName says whether a name is one of a junk or spam folder, in the
// languages junkWords knows (the words are folded fragments).
func isJunkName(name string) bool {
	n := foldText(leafName(name))
	for _, w := range junkWords {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

func isTrashName(name string) bool {
	n := foldText(leafName(name))
	for _, w := range junkWords {
		if strings.Contains(n, w) {
			return false
		}
	}
	if trashExact[n] {
		return true
	}
	for _, w := range trashWords {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

// trashFolder names the one Trash folder of account, or refuses.
func (b *Batcher) trashFolder(ctx context.Context, account string) (string, error) {
	boxes, err := b.Mail.ListMailboxes(ctx, account)
	if err != nil {
		return "", err
	}
	var all, usual []string
	for _, mb := range boxes {
		if !isTrashName(mb.Name) {
			continue
		}
		all = append(all, mb.Name)
		if trashUsual[foldText(leafName(mb.Name))] {
			usual = append(usual, mb.Name)
		}
	}
	switch {
	case len(all) == 1:
		return all[0], nil
	case len(usual) == 1:
		return usual[0], nil
	case len(all) == 0:
		return "", refuse("the account %s has no Trash folder this tool can name, so nothing can be moved there", account)
	}
	return "", refuse("the account %s has %d folders that look like Trash, so this tool cannot tell which one is meant", account, len(all))
}

func (b *Batcher) moveTarget(ctx context.Context, account, target string, create bool) (string, bool, error) {
	t := strings.TrimSpace(target)
	if t == "" {
		return "", false, refuse("moving needs a folder name: --to <folder>")
	}
	if hasAnyControl(t) {
		return "", false, refuse("the folder name has a control character in it")
	}
	if isProtectedMailbox(t) || isOutgoingMailbox(t) || isTrashName(t) {
		return "", false, refuse("moving to %q is not allowed here. Use the action trash for Trash; junk, sent, drafts and outbox are never a target.", t)
	}
	if strings.EqualFold(t, defaultMailbox) {
		return "", false, refuse("the emails are already in the inbox")
	}
	boxes, err := b.Mail.ListMailboxes(ctx, account)
	if err != nil {
		return "", false, err
	}
	for _, mb := range boxes {
		if mb.Name == t {
			return t, false, nil
		}
	}
	if !create {
		return "", false, refuse("the account %s has no folder named exactly %q. Run `apple-mail folders %s`, or add --create to have the owner confirm a new folder.", account, t, account)
	}
	if err := checkNewFolderName(t); err != nil {
		return "", false, err
	}
	for _, mb := range boxes {
		if foldText(mb.Name) == foldText(t) {
			return "", false, refuse("the account %s already has the folder %q, which differs from %q only in letter case. Use that exact name.", account, mb.Name, t)
		}
	}
	return t, true, nil
}

// newFolderPunctuation is the punctuation a new folder name may hold.
const newFolderPunctuation = "-_.,&()'+"

// newFolderMaxRunes is the longest name of a folder this tool creates.
const newFolderMaxRunes = 60

// reservedFolderNames are folded names of the special folders of the mail
// services (and of Apple Mail) in English, that a new folder may not take.
// Trash, junk, sent, drafts and outbox names are also caught by the checks
// every move target passes.
var reservedFolderNames = map[string]bool{
	"posteingang": true, "caixa de entrada": true, "arquivo": true, "archiv": true, "recovered messages": true, "gmail": true,
	"inbox": true, "archive": true, "archives": true, "all mail": true, "allmail": true, "all": true,
	"sent": true, "sent mail": true, "sent items": true, "sent messages": true,
	"drafts": true, "draft": true, "trash": true, "deleted messages": true, "deleted items": true,
	"junk": true, "junk e-mail": true, "junk email": true, "spam": true, "bin": true,
	"outbox": true, "notes": true, "important": true, "starred": true, "flagged": true,
	"[gmail]": true, "[imap]": true, "imap": true,
}

// checkNewFolderName says whether name may be made as a folder: 1 to 60
// characters, no path separator, no control character, not a special folder.
// It is the binary's rule, whatever the caller sends.
func checkNewFolderName(name string) error {
	n := strings.TrimSpace(name)
	if n == "" || utf8.RuneCountInString(n) > newFolderMaxRunes {
		return refuse("a new folder name is 1 to %d characters", newFolderMaxRunes)
	}
	if hasAnyControl(n) {
		return refuse("the folder name has a control character in it")
	}
	// The rule on "/": it is refused. A "/" would make a nested label on Gmail
	// or a sub-folder on IMAP, under a parent this tool would have to guess
	// (and it could land inside [Gmail]/ or a special folder). This tool makes
	// top-level folders only. ":" is refused with it: it is the scope separator.
	if strings.ContainsAny(n, "/\\:") {
		return refuse("a new folder name has no path separator (/, \\ or :): it is made at the top level of the account")
	}
	// One rule, so that the name in the window is the name that is made, and
	// looks like what it is (review F2, D6): letters below U+0250 (Basic Latin,
	// Latin-1, Latin Extended-A and B: Portuguese, German, French, Spanish and
	// the like), ASCII digits, a single space, and - _ . , & ( ) ' + only. No
	// invisible or special space, no combining mark, no letter of another
	// alphabet that looks like a Latin one, no symbol. At least one letter or digit.
	alnum, spaced := false, false
	for _, r := range n {
		switch {
		case r == ' ':
			if spaced {
				return refuse("a new folder name has no two spaces in a row")
			}
			spaced = true
			continue
		case unicode.IsLetter(r) && r < 0x250, r >= '0' && r <= '9':
			alnum = true
		case strings.ContainsRune(newFolderPunctuation, r):
		default:
			return refuse("a new folder name may hold only letters (Latin, with accents), digits, single spaces and %s, and at least one letter or digit", newFolderPunctuation)
		}
		spaced = false
	}
	if !alnum {
		return refuse("a new folder name needs at least one letter or digit")
	}
	if cleanText(n, newFolderMaxRunes+1, false) != n {
		return refuse("the folder name would show differently in the window than it is made")
	}
	if n == "." || n == ".." {
		return refuse("%q is not a folder name", n)
	}
	f := foldText(n)
	// Gmail's own system folders live under [Gmail] or [Google Mail]; nothing
	// this tool makes may look like one of them.
	if strings.HasPrefix(f, "[gmail]") || strings.HasPrefix(f, "[google mail]") {
		return refuse("a new folder name may not start with [Gmail] or [Google Mail]: those are Gmail's own folders")
	}
	if reservedFolderNames[f] || isTrashName(n) || isProtectedMailbox(n) || isOutgoingMailbox(n) || isSentMailbox(n) || isJunkName(n) {
		return refuse("%q is the name of a special folder (inbox, sent, drafts, trash, junk, archive, all mail), so it cannot be made as a new folder", n)
	}
	return nil
}

// securityWords are folded fragments of subjects and senders of sign-in,
// password and verification notices (English, Portuguese, German).
var securityWords = []string{
	"sign-in", "sign in", "signed in", "signin", "log in", "log-in", "login", "logged in",
	"password", "passcode", "passkey", "verification", "verify your", "security alert",
	"security code", "security notice", "two-factor", "two-step", "2fa", "one-time",
	"authentication", "reset your", "new device", "unusual activity", "suspicious", "recovery",
	"inicio de sessao", "iniciar sessao", "iniciou sessao", "palavra-passe", "palavra passe", "senha",
	"verificacao", "codigo de", "seguranca", "autenticacao", "novo dispositivo", "confirme o seu", "confirmar o seu",
	"anmeldung", "angemeldet", "passwort", "kennwort", "bestatigungscode", "sicherheit", "verifizier",
	"bestatigen sie", "zwei-faktor", "neues gerat", "zurucksetzen",
}

// keepWords are folded fragments of subjects of receipts, invoices, orders
// and bookings (English, Portuguese, German). Such mail is never moved to
// Trash by a batch, whatever its sender's other mail looks like.
var keepWords = []string{
	"invoice", "receipt", "statement", "order", "booking", "payment", "ticket", "contract",
	"fatura", "factura", "recibo", "extrato", "encomenda", "reserva", "pagamento", "bilhete", "contrato",
	"rechnung", "quittung", "bestellung", "buchung", "zahlung", "vertrag",
}

func looksLikeRecord(subject string) bool {
	s := foldText(subject)
	for _, w := range keepWords {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

var securitySenders = []string{"security", "account-security", "accounts.google", "appleid", "id.apple.com", "no_reply@email.apple.com"}

func looksLikeSecurityNotice(subject, sender string) bool {
	s, f := foldText(subject), foldText(sender)
	for _, w := range securityWords {
		if strings.Contains(s, w) {
			return true
		}
	}
	for _, w := range securitySenders {
		if strings.Contains(f, w) {
			return true
		}
	}
	return false
}

// senderAddress is the address in a From value, lower case, or "".
func senderAddress(from string) string {
	from = strings.TrimSpace(from)
	if a, err := netmail.ParseAddress(from); err == nil {
		return strings.ToLower(a.Address)
	}
	if i, j := strings.LastIndex(from, "<"), strings.LastIndex(from, ">"); i >= 0 && j > i {
		from = from[i+1 : j]
	}
	from = strings.ToLower(strings.TrimSpace(from))
	if emailRegex.MatchString(from) {
		return from
	}
	return ""
}

func numericOf(ref string) string {
	if r, err := decodeMessageRef(ref); err == nil {
		return r.NumericID
	}
	return ""
}

// writtenTo says whether the owner has sent mail to address. When that cannot
// be ruled out the answer is yes.
//
// It asks each Sent folder by itself, by the name the index gives it, for mail
// with the address among its recipients. A search of every folder would not
// do: the index reports a Gmail message once, and a sent message that also
// carries a label can come back under the label. The match is
// "contains", so a longer address that holds this one also counts: that errs
// towards "written to".
func (b *Batcher) writtenTo(ctx context.Context, address string, sent []string) (bool, error) {
	if len(sent) == 0 {
		return true, refuse("no Sent folder is known, so senders cannot be checked. Nothing was done.")
	}
	for _, folder := range sent {
		res, err := b.Mail.SearchMessages(ctx, SearchQuery{To: address, Mailbox: folder, MailboxExact: true, Limit: 1})
		if err != nil {
			return true, err
		}
		if res.Engine != "index" || res.Fallback {
			return true, refuse("the mail index is not available now, so senders cannot be checked. Run `apple-mail doctor`.")
		}
		if len(res.Messages) > 0 || res.More {
			return true, nil
		}
	}
	return false, nil
}

// bulkSender says whether every sampled email carries a newsletter marker,
// read from its stored source. Anything that cannot be read is a no.
func (b *Batcher) bulkSender(ctx context.Context, refs ...string) bool {
	seen := map[string]bool{}
	for _, ref := range refs {
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		msg, err := b.Mail.GetMessageUncut(ctx, ref, false)
		if err != nil || !msg.FromBroker || !msg.Bulk {
			return false
		}
	}
	return len(seen) > 0
}

// selectItems finds what a batch may hold now. Propose and Run both call it,
// so a proposal is never trusted for what is allowed.
func (b *Batcher) selectItems(ctx context.Context, action BatchAction, account, filter, target string, create bool, most int, now time.Time) (batchSelection, error) {
	var sel batchSelection
	if create && action != BatchMove {
		return sel, refuse("--create is only for move: Trash is the account's own Trash folder, and marking takes no folder")
	}
	if most < 1 || most > batchMaxItems {
		return sel, refuse("a batch holds 1 to %d emails", batchMaxItems)
	}
	acct, own, accounts, err := b.account(ctx, account)
	if err != nil {
		return sel, err
	}
	sel.account = acct.Name
	path, allMail, err := b.inboxPath(ctx, acct)
	if err != nil {
		return sel, err
	}
	sel.path = path
	sent, err := b.sentFolders(ctx, accounts)
	if err != nil {
		return sel, err
	}
	switch action {
	case BatchTrash:
		if strings.TrimSpace(target) != "" {
			return sel, refuse("trash takes no folder: it is always the account's own Trash")
		}
		if sel.target, err = b.trashFolder(ctx, acct.Name); err != nil {
			return sel, err
		}
	case BatchMove:
		if sel.target, sel.newFolder, err = b.moveTarget(ctx, acct.Name, target, create); err != nil {
			return sel, err
		}
	case BatchRead, BatchUnread:
		if strings.TrimSpace(target) != "" {
			return sel, refuse("marking takes no folder")
		}
	default:
		return sel, refuse("unknown action %q: use trash, move, read, unread or restore", string(action))
	}

	q := SearchQuery{}
	if err := ParseFilter(filter, &q, now); err != nil {
		return sel, refuse("%s", err.Error())
	}
	if q.SenderContains == "" && q.SubjectContains == "" && len(q.Words) == 0 {
		return sel, refuse("a batch needs from:, subject: or a word to look for. It never takes a whole inbox.")
	}
	q.Account, q.Mailbox, q.MailboxExact = acct.Name, defaultMailbox, true
	q.Limit, q.Ascending = batchPage, true
	// The label path (Gmail): the index search is of All Mail, newest first
	// (the inbox is mostly recent mail; the 500 rows of a search would
	// otherwise fill with old archive), and Mail's own list of the inbox
	// decides which of those rows may be in the batch.
	var inboxSet map[string]bool
	if path == batchPathLabel {
		if inboxSet, err = b.inboxIDs(ctx, acct.Name); err != nil {
			return sel, err
		}
		q.Mailbox, q.Ascending = allMail, false
	}

	var found []MessageSummary
	seen := map[string]bool{}
	for off := 0; off < batchMaxItems; off += batchPage {
		q.Offset = off
		res, err := b.Mail.SearchMessages(ctx, q)
		if err != nil {
			return sel, err
		}
		if res.Engine != "index" || res.Fallback {
			return sel, refuse("the mail index is not available now, so a batch cannot be selected. Run `apple-mail doctor`.")
		}
		for _, m := range res.Messages {
			id := numericOf(m.ID)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			found = append(found, m)
		}
		if !res.More {
			break
		}
		if off+batchPage >= batchMaxItems {
			sel.more = true
		}
	}

	type candidate struct {
		item BatchItem
		addr string
	}
	var cands []candidate
	bySender := map[string][]int{}
	for _, m := range found {
		it := BatchItem{
			ID: numericOf(m.ID), Date: m.Date.UTC(),
			From:    cleanText(m.Sender, 200, false),
			Subject: cleanText(m.Subject, 200, false),
			ref:     m.ID,
		}
		addr := senderAddress(m.Sender)
		reason := ""
		switch {
		case path == batchPathInbox && (!strings.EqualFold(m.Account, acct.Name) || !strings.EqualFold(m.Mailbox, defaultMailbox)):
			reason = "not in this account's inbox"
		case path == batchPathLabel && (!strings.EqualFold(m.Account, acct.Name) || m.Mailbox != allMail || !inboxSet[it.ID]):
			// Only a row of this account's All Mail that Mail itself lists in
			// the inbox may be in the batch (C2). The rest is archived mail:
			// counted on its own, never "kept back".
			sel.archived++
			continue
		case m.Flagged:
			reason = "flagged"
		case action != BatchTrash:
			// move, read, unread: reversible, no sender or age rules.
		case m.Date.IsZero() || now.Sub(m.Date) < batchMinAge:
			reason = "younger than 48 hours"
		case looksLikeSecurityNotice(m.Subject, m.Sender):
			reason = "looks like a security or sign-in notice"
		case looksLikeRecord(m.Subject):
			reason = "looks like a receipt, an invoice, an order or a booking"
		case addr == "":
			reason = "the sender's address could not be read"
		case own[addr]:
			reason = "sent from one of your own addresses"
		}
		if reason != "" {
			sel.kept = append(sel.kept, BatchKept{BatchItem: it, Reason: reason})
			continue
		}
		bySender[addr] = append(bySender[addr], len(cands))
		cands = append(cands, candidate{it, addr})
	}
	if action == BatchTrash && len(bySender) > batchMaxSenders {
		return sel, refuse("mail from %d different senders matches, and a batch takes at most %d. Name the sender with from:.", len(bySender), batchMaxSenders)
	}
	senders := make([]string, 0, len(bySender))
	for addr := range bySender {
		senders = append(senders, addr)
	}
	sort.Strings(senders)
	why := map[string]string{}
	for _, addr := range senders {
		if action != BatchTrash {
			break // the written-to and newsletter checks are for Trash only
		}
		personal, err := b.writtenTo(ctx, addr, sent)
		if err != nil {
			return sel, err
		}
		if personal {
			why[addr] = "you have written to this sender"
			continue
		}
		if action == BatchTrash {
			idx := bySender[addr]
			if !b.bulkSender(ctx, cands[idx[0]].item.ref, cands[idx[len(idx)-1]].item.ref) {
				why[addr] = "no newsletter marker (List-Unsubscribe or List-Id) on this sender's mail"
			}
		}
	}
	for _, c := range cands {
		if r := why[c.addr]; r != "" {
			sel.kept = append(sel.kept, BatchKept{BatchItem: c.item, Reason: r})
			continue
		}
		sel.items = append(sel.items, c.item)
	}
	if len(sel.items) > most {
		// The oldest stay (the newest on the label path); the rest waits for the next batch.
		sel.items, sel.more = sel.items[:most], true
	}
	return sel, nil
}

// ---- propose

func newBatchID() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func validBatchID(id string) bool {
	if len(id) != 12 {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

func summarise(p *BatchProposal) {
	p.Count = len(p.Items)
	counts := map[string]int{}
	var order []string
	for _, it := range p.Items {
		if counts[it.From] == 0 {
			order = append(order, it.From)
		}
		counts[it.From]++
	}
	sort.SliceStable(order, func(i, j int) bool { return counts[order[i]] > counts[order[j]] })
	p.Senders = []BatchSender{}
	for _, f := range order {
		p.Senders = append(p.Senders, BatchSender{From: f, Count: counts[f]})
	}
	p.Sample = []BatchItem{}
	n := len(p.Items)
	for i := 0; i < n && len(p.Sample) < batchSampleSize; i++ {
		// Spread over the whole batch, oldest to newest.
		at := i
		if n > batchSampleSize {
			at = i * (n - 1) / (batchSampleSize - 1)
		}
		it := p.Items[at]
		p.Sample = append(p.Sample, BatchItem{ID: it.ID, Date: it.Date, From: it.From, Subject: it.Subject})
	}
	p.KeptCount = len(p.Kept)
	if p.Kept == nil {
		p.Kept = []BatchKept{}
	}
	if len(p.Kept) > batchKeptShown {
		p.Kept = p.Kept[:batchKeptShown]
	}
}

// Propose selects a batch and keeps it for Run. It changes nothing in Mail.
// A proposal with no emails gets no id and cannot be run.
func (b *Batcher) Propose(ctx context.Context, action BatchAction, account, filter, target, restoreOf string) (BatchProposal, error) {
	return b.ProposeUpTo(ctx, action, account, filter, target, restoreOf, batchMaxItems)
}

// ProposeUpTo is Propose with a smaller batch: at most `most` emails, the
// oldest ones. Restore always takes its whole batch.
func (b *Batcher) ProposeUpTo(ctx context.Context, action BatchAction, account, filter, target, restoreOf string, most int) (BatchProposal, error) {
	return b.ProposeCreating(ctx, action, account, filter, target, restoreOf, most, false)
}

// ProposeCreating is ProposeUpTo for a move that may make its folder: with
// create, a folder that does not exist is part of the proposal, the window
// says so, and the run makes it only after the owner pressed the button.
func (b *Batcher) ProposeCreating(ctx context.Context, action BatchAction, account, filter, target, restoreOf string, most int, create bool) (BatchProposal, error) {
	if err := b.Gate(ctx); err != nil {
		return BatchProposal{}, err
	}
	now := b.Now()
	p := BatchProposal{Action: action, Created: now.UTC(), Expires: now.Add(batchProposalLife).UTC()}
	if action == BatchRestore {
		if strings.TrimSpace(filter) != "" || strings.TrimSpace(target) != "" || strings.TrimSpace(account) != "" {
			return p, refuse("restore takes only a batch id: it puts back exactly what that batch moved to Trash")
		}
		if create {
			return p, refuse("--create is only for move")
		}
		rec, err := b.restorable(restoreOf)
		if err != nil {
			return p, err
		}
		p.Account, p.RestoreOf, p.Items, p.Path = rec.Account, rec.ID, restoreItems(rec), normPath(rec.Path)
	} else {
		if strings.TrimSpace(restoreOf) != "" {
			return p, refuse("--batch is for restore only")
		}
		sel, err := b.selectItems(ctx, action, account, filter, target, create, most, now)
		if err != nil {
			return p, err
		}
		p.Max = most
		p.Account, p.Target, p.Filter = sel.account, sel.target, strings.TrimSpace(filter)
		p.Create, p.NewFolder, p.Path, p.ArchivedCount = create, sel.newFolder, sel.path, sel.archived
		p.Items, p.Kept, p.More = sel.items, sel.kept, sel.more
	}
	summarise(&p)
	if p.Count == 0 {
		p.Items = []BatchItem{}
		return p, nil
	}
	id, err := newBatchID()
	if err != nil {
		return p, err
	}
	p.ID = id
	if err := b.saveProposal(p); err != nil {
		return p, err
	}
	return p, nil
}

func restoreItems(rec BatchRecord) []BatchItem {
	var items []BatchItem
	for _, it := range rec.Items {
		// done, unsure, and no result at all (a batch that was cut short): all
		// may be in Trash. Restore only takes what it finds there by Message-ID.
		if (it.Status == "done" || it.Status == "unsure" || it.Status == "") && it.MessageID != "" {
			items = append(items, BatchItem{ID: it.ID, Date: it.Date, From: it.From, Subject: it.Subject, MessageID: it.MessageID})
		}
	}
	return items
}

// restorable finds the Trash batch to put back: the one named, or the last
// one that was not put back yet.
func (b *Batcher) restorable(id string) (BatchRecord, error) {
	recs, err := b.Log(0)
	if err != nil {
		return BatchRecord{}, err
	}
	restored := map[string]bool{}
	for _, r := range recs {
		if r.Action == BatchRestore && r.Done > 0 {
			restored[r.RestoreOf] = true
		}
	}
	id = strings.TrimSpace(id)
	for i := len(recs) - 1; i >= 0; i-- {
		r := recs[i]
		if r.Action != BatchTrash {
			if id != "" && r.ID == id {
				return BatchRecord{}, refuse("batch %s did not move mail to Trash, so there is nothing to restore", id)
			}
			continue
		}
		if id != "" && r.ID != id {
			continue
		}
		if id == "" && (restored[r.ID] || len(restoreItems(r)) == 0) {
			continue
		}
		if len(restoreItems(r)) == 0 {
			return BatchRecord{}, refuse("batch %s moved nothing that can be found again", r.ID)
		}
		return r, nil
	}
	if id != "" {
		return BatchRecord{}, refuse("the log has no batch %s", id)
	}
	return BatchRecord{}, refuse("the log has no Trash batch that is still to restore")
}

// ---- run

func sameItems(a, b []BatchItem) bool {
	if len(a) != len(b) {
		return false
	}
	ids := func(items []BatchItem) []string {
		out := make([]string, len(items))
		for i, it := range items {
			out[i] = it.ID
		}
		sort.Strings(out)
		return out
	}
	x, y := ids(a), ids(b)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// Run does a proposed batch after the owner pressed the button in the
// confirmation window. Everything is checked again first.
func (b *Batcher) Run(ctx context.Context, id string) (BatchRecord, error) {
	if NoScriptsOn() {
		return BatchRecord{}, refuse("this run may not drive Mail or open a window (APPLE_MAIL_NO_SCRIPTS is set), so a batch cannot be confirmed")
	}
	if err := b.Gate(ctx); err != nil {
		return BatchRecord{}, err
	}
	id = strings.TrimSpace(id)
	if !validBatchID(id) {
		return BatchRecord{}, refuse("a batch runs only from a proposal. Propose first, show the result to the owner, then run the proposal id.")
	}
	unlock, err := b.lock()
	if err != nil {
		return BatchRecord{}, err
	}
	defer unlock()
	p, err := b.loadProposal(id)
	if err != nil {
		return BatchRecord{}, err
	}
	// One use: whatever happens now, this proposal is gone.
	b.dropProposal(id)
	now := b.Now()
	if now.After(p.Expires) {
		return BatchRecord{}, refuse("proposal %s is older than %d minutes. Nothing was done. Propose again.", id, int(batchProposalLife.Minutes()))
	}
	source := defaultMailbox
	shapeLabel := false // a restore: the account is a Gmail one now, whatever the log says (review D5)
	if p.Action == BatchRestore {
		rec, err := b.restorable(p.RestoreOf)
		if err != nil {
			return BatchRecord{}, err
		}
		items := restoreItems(rec)
		if rec.Account != p.Account || !sameItems(items, p.Items) {
			return BatchRecord{}, refuse("the batch to restore changed since the proposal. Nothing was done. Propose again.")
		}
		if normPath(p.Path) != normPath(rec.Path) {
			return BatchRecord{}, refuse("the batch to restore changed since the proposal. Nothing was done. Propose again.")
		}
		acct, _, _, err := b.account(ctx, p.Account)
		if err != nil {
			return BatchRecord{}, err
		}
		path, _, err := b.inboxPath(ctx, acct)
		if err != nil {
			return BatchRecord{}, err
		}
		shapeLabel = path == batchPathLabel
		p.Items = items
		if source, err = b.trashFolder(ctx, p.Account); err != nil {
			return BatchRecord{}, err
		}
		p.Target = defaultMailbox
	} else {
		target := p.Target
		if p.Action == BatchTrash {
			target = ""
		}
		most := p.Max
		if most == 0 {
			most = batchMaxItems
		}
		sel, err := b.selectItems(ctx, p.Action, p.Account, p.Filter, target, p.Create, most, now)
		if err != nil {
			return BatchRecord{}, err
		}
		// A different way of reading the inbox is a different world from the
		// one the owner was shown, and it is said as such (C1).
		if sel.path != normPath(p.Path) {
			return BatchRecord{}, refuse("the way this account's inbox is read changed since the proposal (%s then, %s now). Nothing was done. Propose again.", normPath(p.Path), sel.path)
		}
		// A folder that appeared, or went, since the proposal is a different
		// world from the one the owner was shown.
		if sel.account != p.Account || sel.target != p.Target || sel.newFolder != p.NewFolder || !sameItems(sel.items, p.Items) {
			return BatchRecord{}, refuse("the matching emails changed since the proposal (%d then, %d now). Nothing was done. Propose again.", len(p.Items), len(sel.items))
		}
		p.Items, p.Kept, p.ArchivedCount = sel.items, sel.kept, sel.archived
	}
	if len(p.Items) == 0 || len(p.Items) > batchMaxItems {
		return BatchRecord{}, refuse("a batch holds 1 to %d emails", batchMaxItems)
	}
	today, err := b.doneSince(now.Add(-24 * time.Hour))
	if err != nil {
		return BatchRecord{}, err
	}
	if today+len(p.Items) > batchMaxPerDay {
		return BatchRecord{}, refuse("batches changed %d emails in the last 24 hours and the limit is %d. Nothing was done.", today, batchMaxPerDay)
	}
	summarise(&p)

	if err := b.mayAsk(now); err != nil {
		return BatchRecord{}, err
	}
	ok, err := b.Confirm(ctx, batchDialog(p))
	b.noteWindow(ok && err == nil)
	if err != nil {
		return BatchRecord{}, refuse("the confirmation window could not be shown (%s). Nothing was done.", firstLine(err.Error()))
	}
	if !ok {
		b.Mail.NoteBatch("batch_declined", map[string]any{"batch": id, "batch_action": string(p.Action), "account": p.Account, "count": len(p.Items)})
		return BatchRecord{}, refuse("the owner did not confirm in the window. Nothing was done. Do not try again unless the owner asks.")
	}

	// First pass, nothing changed yet: find every email and note its
	// Message-ID, so that the log can put back whatever the second pass moves,
	// even when that pass is cut short.
	// On the label path every script that touches mail checks, inside itself,
	// that each email is in Mail's own list of the inbox (of Trash, for a
	// restore) at that moment (C4, S1).
	guard := normPath(p.Path) == batchPathLabel || shapeLabel
	if p.Action != BatchRestore {
		if p.Items, err = b.prepare(ctx, p.Action, p.Account, source, guard, p.Items); err != nil {
			if IsGateError(err) {
				return BatchRecord{}, err
			}
			return BatchRecord{}, refuse("Apple Mail could not be asked about the emails (%s). Nothing was done.", firstLine(err.Error()))
		}
	}
	rec := BatchRecord{
		ID: id, Time: b.Now().UTC(), State: "started", Action: p.Action, Account: p.Account,
		Target: p.Target, NewFolder: p.NewFolder, Path: normPath(p.Path), ArchivedCount: p.ArchivedCount, Filter: p.Filter, RestoreOf: p.RestoreOf, Count: len(p.Items), Items: p.Items,
	}
	// The log line comes first: a batch that cannot be logged does not run.
	if err := b.appendLog(rec); err != nil {
		return BatchRecord{}, refuse("the batch log could not be written (%s). Nothing was done.", firstLine(err.Error()))
	}
	if p.NewFolder {
		// The new folder is made once, by its own script, after the owner's
		// click, under the lock and before the first move. When it cannot be
		// made nothing moves.
		rec.FolderResult = b.makeFolder(ctx, p.Account, p.Target)
	}
	if p.NewFolder && rec.FolderResult != "created" && rec.FolderResult != "existed" {
		rec.Items = make([]BatchItem, len(p.Items))
		copy(rec.Items, p.Items)
		for i := range rec.Items {
			if rec.Items[i].Status == "" {
				rec.Items[i].Status = "not_run"
			}
		}
	} else {
		rec.Items, rec.Unsure = b.apply(ctx, p.Action, p.Account, source, p.Target, guard, p.Items)
	}
	for _, it := range rec.Items {
		switch it.Status {
		case "done":
			rec.Done++
		case "missing":
			rec.Missing++
		case "failed":
			rec.Failed++
		}
	}
	rec.State, rec.Time = "finished", b.Now().UTC()
	logErr := b.appendLog(rec)
	b.Mail.NoteBatch("batch", map[string]any{"batch": id, "batch_action": string(p.Action), "account": p.Account, "to": p.Target, "count": rec.Count, "done": rec.Done, "unsure": rec.Unsure})
	if logErr != nil {
		return rec, fmt.Errorf("the batch ran, but its result could not be added to the log: %w", logErr)
	}
	return rec, nil
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	return cleanText(s, 200, false)
}

// prepare is the first pass of a run. It changes nothing in Mail: it finds
// every email in the source folder and reads its Message-ID. An email that is
// no longer there is "missing". For Trash, an email whose Message-ID cannot be
// read is "failed": nothing goes to Trash that could not be found again. Any
// error ends the run before anything was changed.
func (b *Batcher) prepare(ctx context.Context, action BatchAction, account, source string, guard bool, items []BatchItem) ([]BatchItem, error) {
	out := make([]BatchItem, len(items))
	copy(out, items)
	for start := 0; start < len(out); start += batchChunk {
		chunk := out[start:min(start+batchChunk, len(out))]
		if err := b.Gate(ctx); err != nil {
			return nil, err
		}
		script, err := buildBatchScriptFor(batchLook, account, source, "", scriptOpts{inboxGuard: guard}, chunk)
		if err != nil {
			return nil, err
		}
		raw, err := b.Mail.RunBatchScript(withMinScriptTimeout(ctx, 4*time.Minute), script)
		if err != nil {
			return nil, err
		}
		rows := parseBatchRows(raw)
		for i := range chunk {
			r, ok := rows[chunk[i].ID]
			switch {
			case !ok || r.status == "failed":
				chunk[i].Status = "failed"
			case r.status == "missing" || r.status == "flagged":
				chunk[i].Status = r.status
			case action == BatchTrash && r.messageID == "":
				chunk[i].Status = "failed"
			default:
				chunk[i].MessageID = r.messageID
			}
		}
	}
	return out, nil
}

// apply is the second pass: it runs the scripts, one chunk at a time, over
// the emails the first pass left without a result, and gives each its result.
// It stops at the first chunk that fails: what follows is not_run.
func (b *Batcher) apply(ctx context.Context, action BatchAction, account, source, target string, guard bool, items []BatchItem) ([]BatchItem, bool) {
	all := make([]BatchItem, len(items))
	copy(all, items)
	var todo []int
	for i := range all {
		if all[i].Status == "" {
			todo = append(todo, i)
		}
	}
	out := make([]BatchItem, len(todo))
	for i, at := range todo {
		out[i] = all[at]
	}
	size := batchChunk
	if action == BatchRestore {
		size = batchRestoreChunk
	}
	unsure, stopped := false, false
	for start := 0; start < len(out); start += size {
		end := min(start+size, len(out))
		chunk := out[start:end]
		if stopped {
			for i := range chunk {
				chunk[i].Status = "not_run"
			}
			continue
		}
		err := b.Gate(ctx)
		var raw string
		if err == nil {
			var script string
			if script, err = buildBatchScriptFor(action, account, source, target, scriptOpts{inboxGuard: guard}, chunk); err == nil {
				raw, err = b.Mail.RunBatchScript(withMinScriptTimeout(ctx, 4*time.Minute), script)
			}
		}
		if err != nil {
			status := "not_run"
			if errors.Is(err, ErrMailUnsure) {
				status, unsure = "unsure", true
			}
			for i := range chunk {
				chunk[i].Status = status
			}
			stopped = true
			continue
		}
		rows := parseBatchRows(raw)
		for i := range chunk {
			r, ok := rows[chunk[i].ID]
			if !ok {
				chunk[i].Status = "failed"
				continue
			}
			chunk[i].Status = r.status
			if r.messageID != "" {
				chunk[i].MessageID = r.messageID
			}
		}
	}
	for i, at := range todo {
		all[at] = out[i]
	}
	return all, unsure
}

type batchRow struct{ status, messageID string }

func parseBatchRows(raw string) map[string]batchRow {
	rows := map[string]batchRow{}
	for _, rec := range strings.Split(raw, "\x1e") {
		f := strings.Split(rec, "\x1f")
		if len(f) != 3 {
			continue
		}
		id := strings.TrimSpace(f[0])
		switch f[1] {
		case "done", "missing", "failed", "flagged":
			rows[id] = batchRow{status: f[1], messageID: cleanText(f[2], maxHeaderRunes, false)}
		}
	}
	return rows
}

// ---- scripts

const batchFindLoop = `	repeat with mb in every mailbox of acc
		if (name of mb as text) is targetName then
			set targetBox to mb
			exit repeat
		end if
	end repeat
`

const batchFindTarget = "\tset targetBox to missing value\n" + batchFindLoop + "\tif targetBox is missing value then error \"target_mailbox_not_found\"\n"

// scriptOpts are the choices of one batch script.
type scriptOpts struct {
	// inboxGuard is for the label path (Gmail). On Gmail the lookup of an email
	// by its number through the INBOX mailbox also finds mail that is NOT in
	// the inbox (measured 2026-11-29, G8): the lookup proves nothing there. So
	// the script takes Mail's own list of the folder's ids, once, after the
	// folder is set and before the first email, and an email whose number is
	// not in that list is "missing" and never acted on (C4, S1).
	inboxGuard bool
}

// buildBatchScript makes the script for one chunk on the inbox path. Every
// email is looked up by its number in the one source folder of the one
// account. On an account whose folders are real that lookup is the proof that
// the email is in that folder. It is NOT proof on Gmail, where the lookup
// through INBOX or Trash finds any email of the account: there the script is
// made with inboxGuard.
func buildBatchScript(action BatchAction, account, source, target string, items []BatchItem) (string, error) {
	return buildBatchScriptFor(action, account, source, target, scriptOpts{}, items)
}

// buildBatchScriptFor is buildBatchScript with choices.
func buildBatchScriptFor(action BatchAction, account, source, target string, opts scriptOpts, items []BatchItem) (string, error) {
	if len(items) == 0 || len(items) > batchChunk {
		return "", fmt.Errorf("a batch script takes 1 to %d emails", batchChunk)
	}
	if hasAnyControl(account) || hasAnyControl(source) || hasAnyControl(target) || account == "" || source == "" {
		return "", errors.New("a batch script needs clean account and folder names")
	}
	var list []string
	for _, it := range items {
		n, err := strconv.ParseInt(it.ID, 10, 64)
		if err != nil || n <= 0 {
			return "", fmt.Errorf("%q is not an email number", it.ID)
		}
		if action == BatchRestore {
			if it.MessageID == "" || hasAnyControl(it.MessageID) {
				return "", fmt.Errorf("email %s has no usable Message-ID to find it by", it.ID)
			}
			list = append(list, fmt.Sprintf("{%d, %s}", n, quoteAS(it.MessageID)))
		} else {
			list = append(list, strconv.FormatInt(n, 10))
		}
	}
	head := asPrelude() + asCleanHandler + fmt.Sprintf("set accountName to %s\nset sourceName to %s\nset targetName to %s\nset idList to {%s}\nset outText to \"\"\n",
		quoteAS(account), quoteAS(source), quoteAS(target), strings.Join(list, ", "))
	open := `tell application "Mail"
	if not (exists account accountName) then error "account_not_found"
	set acc to account accountName
	set srcBox to mailbox sourceName of acc
`
	loop, restoreLoop := batchLoop, batchRestoreLoop
	if opts.inboxGuard {
		var err error
		if action == BatchRestore {
			open += "\tset trashIds to id of every message of srcBox\n"
			if restoreLoop, err = guardRestoreLoop(restoreLoop); err != nil {
				return "", err
			}
		} else {
			open += "\tset inboxIds to id of every message of srcBox\n"
			if loop, err = guardLoop(loop); err != nil {
				return "", err
			}
		}
	}
	var act string
	switch action {
	case BatchTrash, BatchMove:
		if target == "" {
			return "", errors.New("moving needs a target folder")
		}
		open += batchFindTarget
		act = "move cand to targetBox"
	case batchLook:
		act = "-- look only"
	case BatchRead:
		act = "set read status of cand to true"
	case BatchUnread:
		act = "set read status of cand to false"
	case BatchRestore:
		if target == "" {
			return "", errors.New("restoring needs a target folder")
		}
		return head + open + batchFindTarget + restoreLoop, nil
	default:
		return "", fmt.Errorf("unknown batch action %q", string(action))
	}
	return head + open + fmt.Sprintf(loop, act), nil
}

// guardLoop adds the inbox check to the loop text: an email is only found when
// its number is in inboxIds. It fails when the text it must change is not there,
// so a change of the loop cannot silently drop the guard.
func guardLoop(loop string) (string, error) {
	const from = "if (id of cand) is idNum then"
	if strings.Count(loop, from) != 1 {
		return "", errors.New("the batch loop has changed: the inbox check has nowhere to go")
	}
	return strings.Replace(loop, from, "if ((id of cand) is idNum) and (idNum is in inboxIds) then", 1), nil
}

// guardRestoreLoop adds the Trash check to the restore loop, at both ways an
// email is found: by the number it had, and by its Message-ID.
func guardRestoreLoop(loop string) (string, error) {
	const byID = "if (message id of c1 as text) is midText then set cand to c1"
	const byMID = "if (count of hits) > 0 then set cand to item 1 of hits"
	if strings.Count(loop, byID) != 1 || strings.Count(loop, byMID) != 1 {
		return "", errors.New("the restore loop has changed: the Trash check has nowhere to go")
	}
	loop = strings.Replace(loop, byID, "if ((message id of c1 as text) is midText) and (idNum is in trashIds) then set cand to c1", 1)
	loop = strings.Replace(loop, byMID, "if (count of hits) > 0 then\n\t\t\t\t\tif (id of (item 1 of hits)) is in trashIds then set cand to item 1 of hits\n\t\t\t\tend if", 1)
	return loop, nil
}

// buildInboxListScript asks Mail for the ids of everything in the INBOX of an
// account, in Mail's own words. It only reads.
func buildInboxListScript(account string) (string, error) {
	if strings.TrimSpace(account) == "" || hasAnyControl(account) {
		return "", errors.New("a listing needs a clean account name")
	}
	return inboxListMarker + "\n" + fmt.Sprintf(`set accountName to %s
tell application "Mail"
	if not (exists account accountName) then error "account_not_found"
	set inboxIds to id of every message of mailbox "INBOX" of account accountName
end tell
set oldDelimiters to AppleScript's text item delimiters
set AppleScript's text item delimiters to ","
set outText to inboxIds as text
set AppleScript's text item delimiters to oldDelimiters
return outText
`, quoteAS(account)), nil
}

// buildCreateFolderScript makes one new folder at the top level of an account,
// when the owner has pressed the button. It answers "existed" when a folder of
// that name is there already, "created" when it made one and found it, and
// stops with an error otherwise. It never moves, marks or deletes anything.
func buildCreateFolderScript(account, name string) (string, error) {
	if strings.TrimSpace(account) == "" || hasAnyControl(account) || strings.TrimSpace(name) == "" || hasAnyControl(name) {
		return "", errors.New("a folder script needs clean account and folder names")
	}
	return createFolderMarker + "\n" + fmt.Sprintf(`set accountName to %s
set targetName to %s
tell application "Mail"
	if not (exists account accountName) then error "account_not_found"
	set acc to account accountName
	set targetBox to missing value
`, quoteAS(account), quoteAS(name)) + batchFindLoop +
		"\tif targetBox is not missing value then return \"existed\"\n\tmake new mailbox with properties {name:targetName} at acc\n" + batchFindLoop +
		"\tif targetBox is missing value then error \"target_mailbox_not_found\"\n\treturn \"created\"\nend tell\n", nil
}

// makeFolder runs the folder script and says what happened: created, existed,
// failed or unsure (Mail did not answer in time, so the folder may exist). It
// runs only inside Run, after the owner's click and under the batch lock, and
// before the first move.
func (b *Batcher) makeFolder(ctx context.Context, account, name string) string {
	if checkNewFolderName(name) != nil || b.Gate(ctx) != nil {
		return "failed"
	}
	script, err := buildCreateFolderScript(account, name)
	if err != nil {
		return "failed"
	}
	raw, err := b.Mail.RunBatchScript(withMinScriptTimeout(ctx, 2*time.Minute), script)
	if err != nil {
		if errors.Is(err, ErrMailUnsure) {
			return "unsure"
		}
		return "failed"
	}
	switch got := strings.TrimSpace(raw); got {
	case "created", "existed":
		return got
	}
	return "failed"
}

const batchLoop = `	repeat with idItem in idList
		set idNum to (idItem as integer)
		set rowState to "missing"
		set msgKey to ""
		set wasFound to false
		try
			set cand to «class mssg» id idNum of srcBox
			if (id of cand) is idNum then
				set wasFound to true
				try
					set msgKey to (message id of cand as text)
				end try
				if (flagged status of cand) then
					set rowState to "flagged"
				else
					%s
					set rowState to "done"
				end if
			end if
		on error
			if wasFound then set rowState to "failed"
		end try
		set outText to outText & (idNum as text) & fieldSep & rowState & fieldSep & my clean(msgKey) & recordSep
	end repeat
end tell
return outText
`

// batchRestoreLoop finds each email in Trash, first by the number it had (Mail
// often keeps it) and then by its Message-ID, and moves it back. An email is
// only taken when its Message-ID is the logged one.
const batchRestoreLoop = `	repeat with pairItem in idList
		set idNum to ((item 1 of pairItem) as integer)
		set midText to ((item 2 of pairItem) as text)
		set rowState to "missing"
		set cand to missing value
		try
			set c1 to «class mssg» id idNum of srcBox
			if (message id of c1 as text) is midText then set cand to c1
		end try
		if cand is missing value then
			try
				with timeout of 20 seconds
					set hits to (every message of srcBox whose message id is midText)
				end timeout
				if (count of hits) > 0 then set cand to item 1 of hits
			end try
		end if
		if cand is not missing value then
			try
				move cand to targetBox
				set rowState to "done"
			on error
				set rowState to "failed"
			end try
		end if
		set outText to outText & (idNum as text) & fieldSep & rowState & fieldSep & "" & recordSep
	end repeat
end tell
return outText
`

// ---- the confirmation window

func actionWords(p BatchProposal) (question, button string) {
	n := len(p.Items)
	emails := "emails"
	if n == 1 {
		emails = "email"
	}
	switch p.Action {
	case BatchTrash:
		return fmt.Sprintf("Move %d %s to Trash?", n, emails), fmt.Sprintf("Move %d to Trash", n)
	case BatchMove:
		if p.NewFolder {
			return fmt.Sprintf("Create the folder %s and move %d %s into it?", clipRunes(p.Target, 60), n, emails), fmt.Sprintf("Create folder and move %d", n)
		}
		return fmt.Sprintf("Move %d %s to the folder %s?", n, emails, clipRunes(p.Target, 60)), fmt.Sprintf("Move %d", n)
	case BatchRead:
		return fmt.Sprintf("Mark %d %s as read?", n, emails), fmt.Sprintf("Mark %d as read", n)
	case BatchUnread:
		return fmt.Sprintf("Mark %d %s as unread?", n, emails), fmt.Sprintf("Mark %d as unread", n)
	}
	return fmt.Sprintf("Put %d %s back in the inbox?", n, emails), fmt.Sprintf("Put %d back", n)
}

func clipRunes(s string, n int) string {
	r := []rune(cleanText(s, n+1, false))
	if len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return string(r)
}

// batchDialog writes the window. Everything that came from an email is cleaned
// and cut, and sits under a plain label, so mail text cannot pose as the
// question or the button.
func batchDialog(p BatchProposal) BatchDialog {
	question, button := actionWords(p)
	var t strings.Builder
	t.WriteString(question + "\n\n")
	if p.Action == BatchRestore {
		fmt.Fprintf(&t, "Account: %s, from Trash\nBatch: %s\n", clipRunes(p.Account, 60), clipRunes(p.RestoreOf, 12))
	} else {
		fmt.Fprintf(&t, "Account: %s, inbox only\nMatching: %s\n", clipRunes(p.Account, 60), clipRunes(p.Filter, 120))
		if p.NewFolder {
			fmt.Fprintf(&t, "New folder: a new folder named %s\n", clipRunes(p.Target, 60))
		}
	}
	t.WriteString("\nSenders:\n")
	for i, s := range p.Senders {
		if i == 5 {
			fmt.Fprintf(&t, "  and %d more\n", len(p.Senders)-5)
			break
		}
		fmt.Fprintf(&t, "  %d from %s\n", s.Count, clipRunes(s.From, 60))
	}
	t.WriteString("\nExamples:\n")
	for _, it := range p.Sample {
		fmt.Fprintf(&t, "  %s  %s\n", it.Date.Local().Format("2 Jan 2006"), clipRunes(it.Subject, 64))
	}
	if p.KeptCount > 0 {
		fmt.Fprintf(&t, "\nLeft alone: %d (recent, personal, flagged, security notices or not newsletters).\n", p.KeptCount)
	}
	if p.ArchivedCount == 1 {
		t.WriteString("\n1 archived email matches too. It is not in the inbox and is not touched.\n")
	} else if p.ArchivedCount > 1 {
		fmt.Fprintf(&t, "\n%d archived emails match too. They are not in the inbox and are not touched.\n", p.ArchivedCount)
	}
	if p.NewFolder {
		fmt.Fprintf(&t, "\nThe folder %s does not exist in this account yet. It will be created\nat the top level of the account when you press the button, and the\nemails move into it.\n", clipRunes(p.Target, 60))
	}
	switch p.Action {
	case BatchTrash:
		t.WriteString("\nThis tool erases nothing. Trash keeps them for a limited time\n(30 days on Gmail); until then they can be put back.")
		if normPath(p.Path) == batchPathLabel {
			t.WriteString("\nGmail removes their labels in Trash; a restore puts them back in the inbox only.")
		}
	case BatchRestore:
		t.WriteString("\nOnly emails that this batch moved to Trash are put back.\nThey return to the inbox. Gmail labels they had do not come back.")
	}
	return BatchDialog{Title: "Apple Mail clean-up", Text: t.String(), Button: button}
}

// ---- how often the window may be shown

type batchWindow struct {
	Time time.Time `json:"time"`
	Yes  bool      `json:"yes"`
}

func (b *Batcher) windowsPath() string { return filepath.Join(b.Dir, "windows.jsonl") }

// noteWindow records that the window was shown and what the answer was.
func (b *Batcher) noteWindow(yes bool) {
	if b.ensureDir() != nil {
		return
	}
	line, err := json.Marshal(batchWindow{Time: b.Now().UTC(), Yes: yes})
	if err != nil {
		return
	}
	if f, err := os.OpenFile(b.windowsPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		f.Write(append(line, '\n'))
		f.Close()
	}
}

// mayAsk refuses when the owner said no (or did not answer) in the last ten
// minutes, or when the window was shown six times in the last hour. A file
// that is there and cannot be read is a refusal.
func (b *Batcher) mayAsk(now time.Time) error {
	data, err := os.ReadFile(b.windowsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return refuse("this tool cannot read when it last asked the owner. Nothing was done.")
	}
	shown := 0
	var lastNo time.Time
	for _, line := range strings.Split(string(data), "\n") {
		var w batchWindow
		if strings.TrimSpace(line) == "" || json.Unmarshal([]byte(line), &w) != nil {
			continue
		}
		if now.Sub(w.Time) < time.Hour {
			shown++
		}
		if !w.Yes && w.Time.After(lastNo) {
			lastNo = w.Time
		}
	}
	if !lastNo.IsZero() && now.Sub(lastNo) < batchQuietAfterNo {
		return refuse("the owner did not confirm a batch a few minutes ago, so this tool does not ask again for %d minutes. Nothing was done. Do not try again unless the owner asks.", int(batchQuietAfterNo.Minutes()))
	}
	if shown >= batchWindowsPerHour {
		return refuse("the confirmation window was shown %d times in the last hour, which is the limit. Nothing was done.", shown)
	}
	return nil
}

// ---- proposals, log, lock

func (b *Batcher) ensureDir() error {
	if b.Dir == "" {
		return errors.New("no folder for batches")
	}
	if err := os.MkdirAll(filepath.Join(b.Dir, "proposals"), 0o700); err != nil {
		return err
	}
	return os.Chmod(b.Dir, 0o700)
}

func (b *Batcher) proposalPath(id string) string {
	return filepath.Join(b.Dir, "proposals", id+".json")
}

func (b *Batcher) saveProposal(p BatchProposal) error {
	if err := b.ensureDir(); err != nil {
		return err
	}
	// Proposals nobody ran are swept out here.
	if old, err := os.ReadDir(filepath.Join(b.Dir, "proposals")); err == nil {
		for _, e := range old {
			if info, err := e.Info(); err == nil && b.Now().Sub(info.ModTime()) > 4*batchProposalLife {
				os.Remove(filepath.Join(b.Dir, "proposals", e.Name()))
			}
		}
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	tmp := b.proposalPath(p.ID) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, b.proposalPath(p.ID))
}

func (b *Batcher) loadProposal(id string) (BatchProposal, error) {
	var p BatchProposal
	data, err := os.ReadFile(b.proposalPath(id))
	if err != nil {
		return p, refuse("there is no proposal %s (a proposal can be run once, within %d minutes). Propose first.", id, int(batchProposalLife.Minutes()))
	}
	if err := json.Unmarshal(data, &p); err != nil || p.ID != id {
		return p, refuse("proposal %s cannot be read. Propose again.", id)
	}
	return p, nil
}

func (b *Batcher) dropProposal(id string) { os.Remove(b.proposalPath(id)) }

func (b *Batcher) logPath() string { return filepath.Join(b.Dir, "log.jsonl") }

func (b *Batcher) appendLog(rec BatchRecord) error {
	if err := b.ensureDir(); err != nil {
		return err
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(b.logPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Log reads the batch log, oldest first: one record per batch, its last
// state. n > 0 keeps the newest n.
func (b *Batcher) Log(n int) ([]BatchRecord, error) {
	data, err := os.ReadFile(b.logPath())
	if errors.Is(err, os.ErrNotExist) {
		return []BatchRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	at := map[string]int{}
	recs := []BatchRecord{}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r BatchRecord
		if json.Unmarshal([]byte(line), &r) != nil || r.ID == "" {
			continue
		}
		if i, ok := at[r.ID]; ok {
			recs[i] = r
			continue
		}
		at[r.ID] = len(recs)
		recs = append(recs, r)
	}
	if n > 0 && len(recs) > n {
		recs = recs[len(recs)-n:]
	}
	return recs, nil
}

// doneSince counts the emails batches changed after t. An email with an
// unsure result counts, and a batch that started and never finished counts in
// full.
func (b *Batcher) doneSince(t time.Time) (int, error) {
	recs, err := b.Log(0)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, r := range recs {
		if r.Time.Before(t) {
			continue
		}
		if r.State != "finished" {
			total += r.Count
			continue
		}
		total += r.Done
		for _, it := range r.Items {
			if it.Status == "unsure" {
				total++
			}
		}
	}
	return total, nil
}

// lock lets one batch run at a time.
func (b *Batcher) lock() (func(), error) {
	if err := b.ensureDir(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(b.Dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, refuse("another batch is running. Wait for it to finish.")
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
