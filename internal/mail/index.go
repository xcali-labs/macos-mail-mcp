package mail

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	sqlite "modernc.org/sqlite"
)

// LocalAccount is the account name used for "On My Mac" mailboxes, which
// belong to no mail account.
const LocalAccount = "local"

const (
	indexEnvVar        = "APPLE_MAIL_MCP_INDEX"
	coreDataEpochShift = 978307200 // seconds from 1970-01-01 to 2001-01-01
)

// ErrBadSearch marks a search the caller got wrong (an unknown account). It is
// reported to the model, never answered by falling back to the slow engine.
var ErrBadSearch = errors.New("bad search")

// copyWindows is how many index rows a search reads for each email it wants,
// one try after the other. One email can sit in several mailboxes (Gmail
// labels), and the copies are merged after reading. When copies use a whole
// window up, the next, wider one is read. The XCOM Broker uses the same steps.
var copyWindows = []int{4, 16, 64}

// ErrTooManyCopies means even the widest window was used up by copies of the
// same emails, so the page could not be listed without leaving emails out.
var ErrTooManyCopies = errors.New("these mailboxes hold too many copies of the same emails to list them reliably. Search one account or one folder")

var registerFoldOnce sync.Once

func registerFold() {
	registerFoldOnce.Do(func() {
		sqlite.MustRegisterDeterministicScalarFunction("fold", 1, func(ctx *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			s, _ := args[0].(string)
			return foldText(s), nil
		})
	})
}

// foldReplacer maps the accented letters of Slovak, French, Portuguese,
// German and other Latin-script languages to plain ones, so "faktura" finds
// "Faktúra" and "kula" finds "Kūla".
var foldReplacer = strings.NewReplacer(
	"á", "a", "à", "a", "â", "a", "ä", "a", "ã", "a", "å", "a",
	"č", "c", "ç", "c", "ď", "d",
	"é", "e", "è", "e", "ê", "e", "ë", "e", "ě", "e",
	"í", "i", "ì", "i", "î", "i", "ï", "i",
	"ĺ", "l", "ľ", "l", "ň", "n", "ñ", "n",
	"ó", "o", "ò", "o", "ô", "o", "ö", "o", "õ", "o",
	"ŕ", "r", "ř", "r", "š", "s", "ß", "ss", "ť", "t",
	"ú", "u", "ù", "u", "û", "u", "ü", "u", "ů", "u",
	"ý", "y", "ÿ", "y", "ž", "z", "œ", "oe", "æ", "ae",
	// Macrons and the other Latin letters of names a mailbox meets (Kūla).
	"ā", "a", "ă", "a", "ą", "a", "ć", "c", "ē", "e", "ę", "e", "ğ", "g",
	"ī", "i", "ı", "i", "ł", "l", "ń", "n", "ō", "o", "ő", "o", "ś", "s",
	"ş", "s", "ș", "s", "ț", "t", "ū", "u", "ű", "u", "ź", "z", "ż", "z",
)

func foldText(s string) string {
	return foldReplacer.Replace(strings.ToLower(s))
}

// IndexEngine searches Mail's own Envelope Index database, read-only. It sees
// every mailbox at once in milliseconds, but only a process that may read
// that file can use it. The usual way to the index is XCOM Broker (broker.go).
type IndexEngine struct {
	path string
	// accounts returns mailbox-URL host (the account id) -> account name.
	accounts func(context.Context) (map[string]string, error)
	// refresh, when set, is called once when a mailbox belongs to an account
	// id the cached names do not know (an account added since).
	refresh func(context.Context) (map[string]string, error)
}

// UseAccountRefresh sets how account names are fetched again when a cached
// list misses an account.
func (e *IndexEngine) UseAccountRefresh(refresh func(context.Context) (map[string]string, error)) {
	e.refresh = refresh
}

// FindIndexPath returns the newest Envelope Index under home, or an error.
func FindIndexPath(home string) (string, error) {
	if p := strings.TrimSpace(os.Getenv(indexEnvVar)); p != "" {
		return p, nil
	}
	matches, err := filepath.Glob(filepath.Join(home, "Library", "Mail", "V*", "MailData", "Envelope Index"))
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return "", errors.New("no Envelope Index found (or no permission to read ~/Library/Mail)")
	}
	version := regexp.MustCompile(`/V(\d+)/MailData/`)
	sort.Slice(matches, func(i, j int) bool {
		vi, vj := 0, 0
		if m := version.FindStringSubmatch(matches[i]); m != nil {
			vi, _ = strconv.Atoi(m[1])
		}
		if m := version.FindStringSubmatch(matches[j]); m != nil {
			vj, _ = strconv.Atoi(m[1])
		}
		return vi > vj
	})
	return matches[0], nil
}

// NewIndexEngine builds an engine for the database at path.
func NewIndexEngine(path string, accounts func(context.Context) (map[string]string, error)) *IndexEngine {
	registerFold()
	return &IndexEngine{path: path, accounts: accounts}
}

func (e *IndexEngine) open() (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: e.path}
	dsn := u.String() + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(3000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

type indexSchema struct {
	hasRead, hasDeleted, hasGlobalID, hasComment, hasSenderTable, hasPrefix bool
	// Used by the CLI filters; each is checked, never assumed.
	hasFlagged, hasConversation, hasSummary, hasAttachments, hasRecipients, hasRecipientType bool
}

func columnsOf(ctx context.Context, db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, "SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		cols[n] = true
	}
	return cols, rows.Err()
}

func readSchema(ctx context.Context, db *sql.DB) (indexSchema, error) {
	msgs, err := columnsOf(ctx, db, "messages")
	if err != nil {
		return indexSchema{}, err
	}
	for _, need := range []string{"subject", "sender", "mailbox", "date_received"} {
		if !msgs[need] {
			return indexSchema{}, fmt.Errorf("messages table has no %q column: unknown index layout", need)
		}
	}
	addrs, err := columnsOf(ctx, db, "addresses")
	if err != nil {
		return indexSchema{}, err
	}
	if !addrs["address"] {
		return indexSchema{}, errors.New("addresses table has no address column: unknown index layout")
	}
	senders, err := columnsOf(ctx, db, "sender_addresses")
	if err != nil {
		return indexSchema{}, err
	}
	summaries, err := columnsOf(ctx, db, "summaries")
	if err != nil {
		return indexSchema{}, err
	}
	attachments, err := columnsOf(ctx, db, "attachments")
	if err != nil {
		return indexSchema{}, err
	}
	recipients, err := columnsOf(ctx, db, "recipients")
	if err != nil {
		return indexSchema{}, err
	}
	return indexSchema{
		hasRead:          msgs["read"],
		hasDeleted:       msgs["deleted"],
		hasGlobalID:      msgs["global_message_id"],
		hasComment:       addrs["comment"],
		hasSenderTable:   senders["sender"] && senders["address"],
		hasPrefix:        msgs["subject_prefix"],
		hasFlagged:       msgs["flagged"],
		hasConversation:  msgs["conversation_id"],
		hasSummary:       msgs["summary"] && summaries["summary"],
		hasAttachments:   attachments["message"] && attachments["name"],
		hasRecipients:    recipients["message"] && recipients["address"],
		hasRecipientType: recipients["message"] && recipients["address"] && recipients["type"],
	}, nil
}

// errNoIndexFeature says which index table or column a filter needs.
func errNoIndexFeature(what string) error {
	return fmt.Errorf("%w: this Mac's mail index has no %s, so that filter cannot be used here", ErrBadSearch, what)
}

type indexMailbox struct {
	id      int64
	account string
	name    string // leaf name, as Mail's scripting shows it
	path    string
}

// parseMailboxURL splits imap://ACCOUNT-ID/%5BGmail%5D/Sent%20Mail into the
// account id and the decoded mailbox path.
func parseMailboxURL(raw string) (scheme, host, path string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return "", "", "", false
	}
	return u.Scheme, u.Host, strings.Trim(u.Path, "/"), true
}

func loadMailboxes(ctx context.Context, db *sql.DB, accounts map[string]string) ([]indexMailbox, error) {
	out, _, err := loadMailboxesCounting(ctx, db, accounts)
	return out, err
}

// rawMailbox is one row of Mail's mailboxes table before names are worked out.
// The XCOM Broker client gets the same two values from `mail.mailboxes`.
type rawMailbox struct {
	id  int64
	url string
}

// mailboxesFor loads the mailboxes, asking for fresh account names once when
// a mailbox belongs to an account the names do not cover.
func (e *IndexEngine) mailboxesFor(ctx context.Context, db *sql.DB, accounts map[string]string) ([]indexMailbox, error) {
	raw, err := loadRawMailboxes(ctx, db)
	if err != nil {
		return nil, err
	}
	return resolveWithRefresh(ctx, raw, accounts, e.refresh), nil
}

// resolveWithRefresh works out the mailboxes. When some belong to an account
// the names do not know, it asks refresh once and uses the fresh names; if
// that fails it keeps what the cached names give.
func resolveWithRefresh(ctx context.Context, raw []rawMailbox, accounts map[string]string, refresh func(context.Context) (map[string]string, error)) []indexMailbox {
	out, unknown := resolveMailboxes(raw, accounts)
	if unknown == 0 || refresh == nil {
		return out
	}
	fresh, err := refresh(ctx)
	if err != nil {
		return out
	}
	out, _ = resolveMailboxes(raw, fresh)
	return out
}

func loadRawMailboxes(ctx context.Context, db *sql.DB) ([]rawMailbox, error) {
	rows, err := db.QueryContext(ctx, "SELECT ROWID, url FROM mailboxes")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var raw []rawMailbox
	for rows.Next() {
		var id int64
		var u sql.NullString
		if err := rows.Scan(&id, &u); err != nil {
			return nil, err
		}
		raw = append(raw, rawMailbox{id: id, url: u.String})
	}
	return raw, rows.Err()
}

func loadMailboxesCounting(ctx context.Context, db *sql.DB, accounts map[string]string) ([]indexMailbox, int, error) {
	raw, err := loadRawMailboxes(ctx, db)
	if err != nil {
		return nil, 0, err
	}
	out, unknown := resolveMailboxes(raw, accounts)
	return out, unknown, nil
}

// resolveMailboxes turns mailbox rows into mailboxes with account and name.
// unknown counts mailboxes of an account the names do not cover.
func resolveMailboxes(raw []rawMailbox, accounts map[string]string) ([]indexMailbox, int) {
	var out []indexMailbox
	unknown := 0
	for _, r := range raw {
		scheme, host, path, ok := parseMailboxURL(r.url)
		if !ok || path == "" {
			continue
		}
		name := path
		if i := strings.LastIndex(path, "/"); i >= 0 {
			name = path[i+1:]
		}
		account := LocalAccount
		if scheme != "local" {
			known, found := accounts[host]
			if !found {
				unknown++
				continue // a removed account: its mail is not in Mail any more
			}
			account = known
		}
		out = append(out, indexMailbox{id: r.id, account: account, name: name, path: path})
	}
	return out, unknown
}

func selectMailboxes(all []indexMailbox, q SearchQuery) ([]indexMailbox, error) {
	wantAccount := foldText(strings.TrimSpace(q.Account))
	wantMailbox := foldText(strings.TrimSpace(q.Mailbox))
	accountSeen := false
	var picked []indexMailbox
	for _, mb := range all {
		if wantAccount != "" && foldText(mb.account) != wantAccount {
			continue
		}
		accountSeen = true
		if wantMailbox == "" {
			if isProtectedMailbox(mb.name) {
				continue // trash and junk only when asked for by name
			}
			picked = append(picked, mb)
			continue
		}
		if q.MailboxExact {
			if foldText(mb.name) == wantMailbox || foldText(mb.path) == wantMailbox {
				picked = append(picked, mb)
			}
			continue
		}
		if foldText(mb.name) == wantMailbox || strings.Contains(foldText(mb.path), wantMailbox) {
			picked = append(picked, mb)
		}
	}
	if wantAccount != "" && !accountSeen {
		return nil, fmt.Errorf("%w: account %q not found; call list_accounts for the names", ErrBadSearch, q.Account)
	}
	return picked, nil
}

func likeArg(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(foldText(s)) + "%"
}

// pageOf is the page size and the skip count of a query: a limit of 0 means
// 50, nothing is above maxSearchLimit, and a negative offset is 0.
func pageOf(q SearchQuery) (limit, offset int) {
	limit = q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}
	offset = q.Offset
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// newSummary builds the one value a search returns for a message. date is in
// unix seconds. The index engine and the XCOM Broker client both use it, so
// they cannot drift apart.
func newSummary(id int64, subject, address, name string, date int64, read bool, mb indexMailbox, flagged, hasAttachment bool) MessageSummary {
	sender := address
	if name != "" {
		sender = name + " <" + address + ">"
	}
	return MessageSummary{
		ID:            strconv.FormatInt(id, 10),
		Subject:       subject,
		Sender:        sender,
		Date:          time.Unix(date, 0).UTC(),
		Read:          read,
		Mailbox:       mb.name,
		Account:       mb.account,
		Flagged:       flagged,
		HasAttachment: hasAttachment,
	}
}

// Search runs the query. Without an account or mailbox it covers everything.
func (e *IndexEngine) Search(ctx context.Context, q SearchQuery) (SearchResult, error) {
	accounts, err := e.accounts(ctx)
	if err != nil {
		return SearchResult{}, fmt.Errorf("read account names: %w", err)
	}
	db, err := e.open()
	if err != nil {
		return SearchResult{}, err
	}
	defer db.Close()

	schema, err := readSchema(ctx, db)
	if err != nil {
		return SearchResult{}, err
	}
	mailboxes, err := e.mailboxesFor(ctx, db, accounts)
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
	byID := make(map[int64]indexMailbox, len(picked))
	ids := make([]string, 0, len(picked))
	for _, mb := range picked {
		byID[mb.id] = mb
		ids = append(ids, strconv.FormatInt(mb.id, 10))
	}

	var shift int64
	var newest sql.NullInt64
	if err := db.QueryRowContext(ctx, "SELECT MAX(date_received) FROM messages").Scan(&newest); err != nil {
		return SearchResult{}, err
	}
	if newest.Valid && newest.Int64 < 1_000_000_000 {
		shift = coreDataEpochShift
	}

	// messages.sender points straight at addresses on current macOS. Older
	// layouts went through sender_addresses, so that stays as a second try.
	senderJoin := "LEFT JOIN addresses a1 ON m.sender = a1.ROWID"
	senderAddr := "COALESCE(a1.address, '')"
	senderName := "''"
	if schema.hasComment {
		senderName = "COALESCE(a1.comment, '')"
	}
	if schema.hasSenderTable {
		senderJoin += " LEFT JOIN sender_addresses sa ON a1.ROWID IS NULL AND m.sender = sa.sender LEFT JOIN addresses a2 ON sa.address = a2.ROWID"
		senderAddr = "COALESCE(a1.address, a2.address, '')"
		if schema.hasComment {
			senderName = "COALESCE(a1.comment, a2.comment, '')"
		}
	}
	subjectCol := "COALESCE(s.subject, '')"
	if schema.hasPrefix {
		subjectCol = "COALESCE(m.subject_prefix, '') || COALESCE(s.subject, '')"
	}
	readCol, globalCol, flaggedCol, attCol := "1", "0", "0", "0"
	if schema.hasRead {
		readCol = "COALESCE(m.read, 0)"
	}
	if schema.hasGlobalID {
		globalCol = "COALESCE(m.global_message_id, 0)"
	}
	if schema.hasFlagged {
		flaggedCol = "COALESCE(m.flagged, 0)"
	}
	if schema.hasAttachments {
		attCol = "EXISTS(SELECT 1 FROM attachments at0 WHERE at0.message = m.ROWID)"
	}
	extraJoin := ""

	where := []string{"m.mailbox IN (" + strings.Join(ids, ",") + ")"}
	args := []any{}
	if q.conversation != 0 {
		where = append(where, "m.conversation_id = ?")
		args = append(args, q.conversation)
	}
	if schema.hasDeleted {
		where = append(where, "COALESCE(m.deleted, 0) = 0")
	}
	if q.UnreadOnly {
		if !schema.hasRead {
			return SearchResult{}, errors.New("index has no read column")
		}
		where = append(where, "COALESCE(m.read, 0) = 0")
	}
	if q.SubjectContains != "" {
		where = append(where, `fold(COALESCE(s.subject, '')) LIKE ? ESCAPE '\'`)
		args = append(args, likeArg(q.SubjectContains))
	}
	if q.SenderContains != "" {
		cond := "fold(" + senderAddr + `) LIKE ? ESCAPE '\'`
		args = append(args, likeArg(q.SenderContains))
		if schema.hasComment {
			cond = "(" + cond + " OR fold(" + senderName + `) LIKE ? ESCAPE '\')`
			args = append(args, likeArg(q.SenderContains))
		}
		where = append(where, cond)
	}
	if q.DateFrom != nil {
		where = append(where, "m.date_received >= ?")
		args = append(args, q.DateFrom.Unix()-shift)
	}
	if q.DateTo != nil {
		where = append(where, "m.date_received <= ?")
		args = append(args, q.DateTo.Unix()-shift)
	}
	if q.ReadOnly {
		if !schema.hasRead {
			return SearchResult{}, errNoIndexFeature("read column")
		}
		where = append(where, "COALESCE(m.read, 0) = 1")
	}
	if q.FlaggedOnly {
		if !schema.hasFlagged {
			return SearchResult{}, errNoIndexFeature("flagged column")
		}
		where = append(where, "COALESCE(m.flagged, 0) = 1")
	}
	if q.HasAttachment || q.Filename != "" {
		if !schema.hasAttachments {
			return SearchResult{}, errNoIndexFeature("attachments table")
		}
		cond := "EXISTS(SELECT 1 FROM attachments at1 WHERE at1.message = m.ROWID"
		if q.Filename != "" {
			cond += ` AND fold(COALESCE(at1.name, '')) LIKE ? ESCAPE '\'`
			args = append(args, likeArg(q.Filename))
		}
		where = append(where, cond+")")
	}
	for _, rc := range []struct {
		value string
		cc    bool
	}{{q.To, false}, {q.Cc, true}} {
		if rc.value == "" {
			continue
		}
		if !schema.hasRecipients || (rc.cc && !schema.hasRecipientType) {
			return SearchResult{}, errNoIndexFeature("recipients table")
		}
		cond := `EXISTS(SELECT 1 FROM recipients r1 JOIN addresses ra ON r1.address = ra.ROWID WHERE r1.message = m.ROWID AND (fold(COALESCE(ra.address, '')) LIKE ? ESCAPE '\'`
		args = append(args, likeArg(rc.value))
		if schema.hasComment {
			cond += ` OR fold(COALESCE(ra.comment, '')) LIKE ? ESCAPE '\'`
			args = append(args, likeArg(rc.value))
		}
		cond += ")"
		if rc.cc {
			cond += " AND r1.type = " + strconv.Itoa(recipientTypeCc)
		}
		where = append(where, cond+")")
	}
	if len(q.Words) > 0 {
		summaryCol := "''"
		if schema.hasSummary {
			extraJoin = "LEFT JOIN summaries su ON m.summary = su.ROWID"
			summaryCol = "COALESCE(su.summary, '')"
		}
		for _, w := range q.Words {
			where = append(where, `(fold(COALESCE(s.subject, '')) LIKE ? ESCAPE '\' OR fold(`+senderAddr+`) LIKE ? ESCAPE '\' OR fold(`+senderName+`) LIKE ? ESCAPE '\' OR fold(`+summaryCol+`) LIKE ? ESCAPE '\')`)
			arg := likeArg(w)
			args = append(args, arg, arg, arg, arg)
		}
	}

	limit, offset := pageOf(q)
	order := "DESC"
	if q.Ascending {
		order = "ASC"
	}
	query := fmt.Sprintf(`SELECT m.ROWID, %s, %s, %s, m.mailbox, COALESCE(m.date_received, 0), %s, %s, %s, %s
FROM messages m
LEFT JOIN subjects s ON m.subject = s.ROWID
%s
%s
WHERE %s
ORDER BY m.date_received %s, m.ROWID %s
LIMIT ?`, subjectCol, senderAddr, senderName, readCol, globalCol, flaggedCol, attCol, senderJoin, extraJoin, strings.Join(where, " AND "), order, order)
	// Gmail lists one message in several mailboxes, so read more rows than the
	// page holds and merge the copies. window is how many rows one try reads.
	// used reports how many it got: fewer than window means the index had no
	// more rows that match.
	readWindow := func(window int) (msgs []MessageSummary, more bool, used int, err error) {
		rows, err := db.QueryContext(ctx, query, append(args[:len(args):len(args)], window)...)
		if err != nil {
			return nil, false, 0, err
		}
		defer rows.Close()
		seen := map[int64]int{}
		for rows.Next() {
			used++
			var id, mailboxID, date, global int64
			var read, flagged, hasAtt int
			var subject, address, name string
			if err := rows.Scan(&id, &subject, &address, &name, &mailboxID, &date, &read, &global, &flagged, &hasAtt); err != nil {
				return nil, false, 0, err
			}
			mb := byID[mailboxID]
			msg := newSummary(id, subject, address, name, date+shift, read != 0, mb, flagged != 0, hasAtt != 0)
			if global != 0 {
				if at, dup := seen[global]; dup {
					if isAllMail(msgs[at].Mailbox) && !isAllMail(mb.name) {
						msgs[at] = msg // prefer the real folder over Gmail's All Mail
					}
					continue
				}
				seen[global] = len(msgs)
			}
			if len(msgs) >= offset+limit {
				return msgs, true, used, rows.Err()
			}
			msgs = append(msgs, msg)
		}
		return msgs, false, used, rows.Err()
	}

	// A window that copies used up before the page was known to be complete
	// is read again, wider. A page is never cut short without saying so, and
	// More is never wrong.
	var msgs []MessageSummary
	more, complete := false, false
	for _, perMessage := range copyWindows {
		window := (offset+limit)*perMessage + 1
		var used int
		msgs, more, used, err = readWindow(window)
		if err != nil {
			return SearchResult{}, err
		}
		if more || used < window {
			complete = true
			break
		}
	}
	if !complete {
		return SearchResult{}, ErrTooManyCopies
	}
	if offset >= len(msgs) {
		msgs = nil
	} else {
		msgs = msgs[offset:]
	}
	for i := range msgs {
		msgs[i].ID = encodeMessageRef(msgs[i].Account, msgs[i].Mailbox, msgs[i].ID)
	}
	return SearchResult{Messages: msgs, Engine: "index", More: more}, nil
}

// sentMailboxNames are lower-case, accent-free names of sent-mail folders.
var sentMailboxNames = map[string]bool{
	"sent": true, "sent mail": true, "sent messages": true, "sent items": true,
	"envoyes": true, "messages envoyes": true, "elements envoyes": true,
	"odoslane": true, "odoslana posta": true, "odoslane spravy": true, "odoslane polozky": true,
	"gesendet": true, "gesendete objekte": true, "gesendete nachrichten": true,
	"enviados": true, "enviadas": true, "itens enviados": true, "mensagens enviadas": true,
	"e-mails enviados": true, "emails enviados": true, "correio enviado": true,
	"gesendete elemente": true, "gesendete e-mails": true,
}

// KnownRecipient reports whether address received mail from a sent-mail folder.
// Only mail the user sent counts: an incoming email cannot put anyone on this list.
func (e *IndexEngine) KnownRecipient(ctx context.Context, address string) (bool, error) {
	db, err := e.open()
	if err != nil {
		return false, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT ROWID, url FROM mailboxes")
	if err != nil {
		return false, err
	}
	var ids []string
	for rows.Next() {
		var id int64
		var raw sql.NullString
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return false, err
		}
		_, _, path, ok := parseMailboxURL(raw.String)
		if !ok {
			continue
		}
		name := path
		if j := strings.LastIndex(path, "/"); j >= 0 {
			name = path[j+1:]
		}
		if sentMailboxNames[foldText(name)] {
			ids = append(ids, strconv.FormatInt(id, 10))
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(ids) == 0 {
		return false, nil
	}
	var found int
	err = db.QueryRowContext(ctx, `SELECT EXISTS(
SELECT 1 FROM recipients r
JOIN addresses a ON r.address = a.ROWID
JOIN messages m ON r.message = m.ROWID
WHERE a.address = ? COLLATE NOCASE AND m.mailbox IN (`+strings.Join(ids, ",")+`))`, address).Scan(&found)
	return found == 1, err
}

// SentMessages lists messages from sent folders, spread evenly from newest to
// oldest so a sample covers years, not one busy week. Page 0, 1, 2 give
// different messages.
func (e *IndexEngine) SentMessages(ctx context.Context, size, page int) ([]SentRef, error) {
	accounts, err := e.accounts(ctx)
	if err != nil {
		return nil, err
	}
	db, err := e.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	mailboxes, err := e.mailboxesFor(ctx, db, accounts)
	if err != nil {
		return nil, err
	}
	byID := map[int64]indexMailbox{}
	var ids []string
	for _, mb := range mailboxes {
		if sentMailboxNames[foldText(mb.name)] {
			byID[mb.id] = mb
			ids = append(ids, strconv.FormatInt(mb.id, 10))
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("no sent folder found")
	}
	in := "m.mailbox IN (" + strings.Join(ids, ",") + ")"
	var total int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages m WHERE "+in+" AND COALESCE(m.deleted, 0) = 0").Scan(&total); err != nil {
		return nil, err
	}
	if total == 0 {
		return nil, nil
	}
	stride := total / size
	if stride < 1 {
		stride = 1
	}
	var shift int64
	var newest sql.NullInt64
	if err := db.QueryRowContext(ctx, "SELECT MAX(date_received) FROM messages").Scan(&newest); err != nil {
		return nil, err
	}
	if newest.Valid && newest.Int64 < 1_000_000_000 {
		shift = coreDataEpochShift
	}
	rows, err := db.QueryContext(ctx, `SELECT id, box, date, COALESCE((SELECT a.address FROM recipients r JOIN addresses a ON r.address = a.ROWID WHERE r.message = id ORDER BY r.position LIMIT 1), '')
FROM (SELECT m.ROWID AS id, m.mailbox AS box, COALESCE(m.date_received, 0) AS date, ROW_NUMBER() OVER (ORDER BY m.date_received DESC) AS n
      FROM messages m WHERE `+in+` AND COALESCE(m.deleted, 0) = 0)
WHERE (n + ?) % ? = 0 LIMIT ?`, page, stride, size)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SentRef
	for rows.Next() {
		var id, box, date int64
		var to string
		if err := rows.Scan(&id, &box, &date, &to); err != nil {
			return nil, err
		}
		mb := byID[box]
		out = append(out, SentRef{ID: encodeMessageRef(mb.account, mb.name, strconv.FormatInt(id, 10)), To: to, Date: time.Unix(date+shift, 0).UTC()})
	}
	return out, rows.Err()
}

func isAllMail(name string) bool {
	n := foldText(name)
	return n == "all mail" || n == "tous les messages" || n == "vsetky spravy" ||
		n == "alle nachrichten" || n == "todo o correio" || n == "todos os e-mails"
}

// AccountHosts lists the account ids in the mailbox URLs, each mapped to itself.
// index-check uses it to time a search without needing Mail's account names.
func (e *IndexEngine) AccountHosts(ctx context.Context) (map[string]string, error) {
	db, err := e.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT url FROM mailboxes")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var raw sql.NullString
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if _, host, _, ok := parseMailboxURL(raw.String); ok && host != "" {
			out[host] = host
		}
	}
	return out, rows.Err()
}

// IndexReport is what index-check prints: structure and timings, never content.
type IndexReport struct {
	Path           string
	Messages       int64
	Mailboxes      int
	MessageColumns []string
	AddressColumns []string
	SenderTable    bool
	OpenAndCount   time.Duration
	RecipientCols  []string
	SentFolders    int
}

// Check opens the index and reports its shape. It reads no message content.
func (e *IndexEngine) Check(ctx context.Context) (IndexReport, error) {
	start := time.Now()
	db, err := e.open()
	if err != nil {
		return IndexReport{}, err
	}
	defer db.Close()
	r := IndexReport{Path: e.path}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages").Scan(&r.Messages); err != nil {
		return r, err
	}
	r.OpenAndCount = time.Since(start)
	var boxes int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mailboxes").Scan(&boxes); err != nil {
		return r, err
	}
	r.Mailboxes = boxes
	msgCols, err := columnsOf(ctx, db, "messages")
	if err != nil {
		return r, err
	}
	addrCols, err := columnsOf(ctx, db, "addresses")
	if err != nil {
		return r, err
	}
	senderCols, err := columnsOf(ctx, db, "sender_addresses")
	if err != nil {
		return r, err
	}
	for c := range msgCols {
		r.MessageColumns = append(r.MessageColumns, c)
	}
	for c := range addrCols {
		r.AddressColumns = append(r.AddressColumns, c)
	}
	sort.Strings(r.MessageColumns)
	sort.Strings(r.AddressColumns)
	r.SenderTable = len(senderCols) > 0
	recipCols, err := columnsOf(ctx, db, "recipients")
	if err != nil {
		return r, err
	}
	for c := range recipCols {
		r.RecipientCols = append(r.RecipientCols, c)
	}
	sort.Strings(r.RecipientCols)
	rows, err := db.QueryContext(ctx, "SELECT url FROM mailboxes")
	if err != nil {
		return r, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw sql.NullString
		if err := rows.Scan(&raw); err != nil {
			return r, err
		}
		if _, _, path, ok := parseMailboxURL(raw.String); ok {
			name := path
			if j := strings.LastIndex(path, "/"); j >= 0 {
				name = path[j+1:]
			}
			if sentMailboxNames[foldText(name)] {
				r.SentFolders++
			}
		}
	}
	return r, rows.Err()
}

// recipientTypeCc is the recipients.type value of a cc recipient (0 is to,
// 2 is bcc). doctor prints the counts per type so this can be checked.
const recipientTypeCc = 1

// ErrNoThreads means the index has no conversation column.
var ErrNoThreads = errors.New("this Mac's mail index has no conversations, so only the one message can be shown")

// Thread lists every message of the conversation numericID belongs to, in
// every folder except trash and junk, oldest first, Gmail copies merged.
func (e *IndexEngine) Thread(ctx context.Context, numericID string) (SearchResult, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(numericID), 10, 64)
	if err != nil {
		return SearchResult{}, errors.New("message id must be a number")
	}
	db, err := e.open()
	if err != nil {
		return SearchResult{}, err
	}
	schema, err := readSchema(ctx, db)
	if err != nil {
		db.Close()
		return SearchResult{}, err
	}
	if !schema.hasConversation {
		db.Close()
		return SearchResult{}, ErrNoThreads
	}
	var conv sql.NullInt64
	err = db.QueryRowContext(ctx, "SELECT conversation_id FROM messages WHERE ROWID = ?", id).Scan(&conv)
	db.Close()
	if errors.Is(err, sql.ErrNoRows) {
		return SearchResult{}, fmt.Errorf("message %d is not in the mail index", id)
	}
	if err != nil {
		return SearchResult{}, err
	}
	if !conv.Valid || conv.Int64 == 0 {
		return SearchResult{}, ErrNoThreads
	}
	return e.Search(ctx, SearchQuery{Limit: maxSearchLimit, Ascending: true, conversation: conv.Int64})
}

// Ref turns a bare numeric message id into a full reference (account,
// mailbox and id), so the slow Mail lookup knows where to look.
func (e *IndexEngine) Ref(ctx context.Context, numericID string) (string, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(numericID), 10, 64)
	if err != nil {
		return "", errors.New("message id must be a number")
	}
	accounts, err := e.accounts(ctx)
	if err != nil {
		return "", err
	}
	db, err := e.open()
	if err != nil {
		return "", err
	}
	defer db.Close()
	var box int64
	err = db.QueryRowContext(ctx, "SELECT mailbox FROM messages WHERE ROWID = ?", id).Scan(&box)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("message %d is not in the mail index", id)
	}
	if err != nil {
		return "", err
	}
	mailboxes, err := e.mailboxesFor(ctx, db, accounts)
	if err != nil {
		return "", err
	}
	for _, mb := range mailboxes {
		if mb.id == box {
			return encodeMessageRef(mb.account, mb.name, strconv.FormatInt(id, 10)), nil
		}
	}
	return "", fmt.Errorf("message %d is in a mailbox of an account Mail no longer has", id)
}

// IndexFeatures is what doctor prints about the index: which filters work
// here and how recipients are typed. Counts only, never content.
type IndexFeatures struct {
	Messages       int64
	Flagged        bool
	Threads        bool
	Previews       bool
	Attachments    bool
	Recipients     bool
	RecipientTypes map[int]int64
}

func (e *IndexEngine) Features(ctx context.Context) (IndexFeatures, error) {
	db, err := e.open()
	if err != nil {
		return IndexFeatures{}, err
	}
	defer db.Close()
	schema, err := readSchema(ctx, db)
	if err != nil {
		return IndexFeatures{}, err
	}
	f := IndexFeatures{Flagged: schema.hasFlagged, Threads: schema.hasConversation, Previews: schema.hasSummary, Attachments: schema.hasAttachments, Recipients: schema.hasRecipients}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages").Scan(&f.Messages); err != nil {
		return f, err
	}
	if schema.hasRecipientType {
		rows, err := db.QueryContext(ctx, "SELECT COALESCE(type, -1), COUNT(*) FROM recipients GROUP BY type")
		if err != nil {
			return f, err
		}
		defer rows.Close()
		f.RecipientTypes = map[int]int64{}
		for rows.Next() {
			var t int
			var n int64
			if err := rows.Scan(&t, &n); err != nil {
				return f, err
			}
			f.RecipientTypes[t] = n
		}
		return f, rows.Err()
	}
	return f, nil
}
