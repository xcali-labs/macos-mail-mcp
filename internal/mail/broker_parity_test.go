package mail

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// THE DIFFERENTIAL TEST. It runs the same searches through the Go index
// engine (opened directly on a synthetic Envelope Index) and through the Go
// client of the XCOM Broker talking to the real Rust server loop
// (examples/test_server of the XCOM repo) on the same file, and compares the
// results field by field. It is skipped unless XCOM_BROKER_TEST_SERVER names
// the test_server binary.
//
// A difference is never hidden here. Where the broker has a deliberate rule
// (it refuses a search, or cuts a long text), the test asserts that exact
// behaviour. Anything else that differs is a failing comparison.

const parityServerEnv = "XCOM_BROKER_TEST_SERVER"

const paritySystemRegistry = `
version = 1
[hosts.mac]
os = "macos"
[[channel]]
id = "mail.apple-cli"
name = "Mail CLI"
host = "mac"
kind = "mail"
capabilities = ["mail.search"]
interface = { type = "cli", name = "apple-mail" }
[[channel]]
id = "mail.apple-mcp"
name = "Mail MCP"
host = "mac"
kind = "mail"
capabilities = ["mail.search"]
interface = { type = "mcp", name = "apple-mail" }
`

func parityAccounts(context.Context) (map[string]string, error) {
	return map[string]string{"ACC-1": "Google", "ACC-2": "Work", "ACC-3": "Kūla"}, nil
}

// parityBase is the date of the newest ordinary message (unix seconds).
const parityBase = int64(1793000000)

type parityMsg struct {
	id, subject, sender, mailbox int64
	prefix                       string
	date                         int64 // unix seconds
	read, deleted                bool
	global, conv                 int64
	flagged                      bool
	summary                      int64 // 0 = NULL
}

// parityFixture holds the rows before they are written, so the queries can
// refer to real ids and dates.
type parityFixture struct {
	subjects    []string // ROWID = index+1; "\x00" means NULL subject text
	subjectID   map[string]int64
	msgs        []parityMsg
	attachments [][2]any // message, name
	recipients  [][4]int64
	summaries   []string
	nextAtt     int
}

func (f *parityFixture) subj(s string) int64 {
	if id, ok := f.subjectID[s]; ok {
		return id
	}
	f.subjects = append(f.subjects, s)
	id := int64(len(f.subjects))
	f.subjectID[s] = id
	return id
}

func (f *parityFixture) summary(s string) int64 {
	f.summaries = append(f.summaries, s)
	return int64(len(f.summaries))
}

func (f *parityFixture) add(m parityMsg) { f.msgs = append(f.msgs, m) }

func (f *parityFixture) attach(msg int64, names ...string) {
	for _, n := range names {
		f.attachments = append(f.attachments, [2]any{msg, n})
	}
}

// Mailbox ids of the fixture.
const (
	mbInbox    = 1  // ACC-1 INBOX
	mbAllMail  = 2  // ACC-1 [Gmail]/All Mail
	mbSent     = 3  // ACC-1 [Gmail]/Sent Mail
	mbTrash    = 4  // ACC-1 Trash
	mbJunk     = 5  // ACC-1 Junk
	mbWork     = 6  // ACC-2 INBOX
	mbWorkSent = 7  // ACC-2 Sent Items
	mbAlpha    = 8  // ACC-2 Projects/Alpha
	mbLocal    = 9  // local Old letters
	mbKula     = 10 // ACC-3 INBOX
	mbKulaAll  = 11 // ACC-3 Tous les messages
	mbGone     = 12 // removed account
	mbArchive  = 13 // ACC-2 Archive été
	mbDeleted  = 14 // ACC-2 Deleted Items (protected)
	mbSlovak   = 15 // ACC-3 Všetky správy (Slovak All Mail)
	mbSlash    = 16 // ACC-3 Folder/ (trailing slash in the URL)
)

// Address ids.
const (
	adBank = 1 + iota
	adIvan
	adFriend
	adBoss
	adAB
	adAXB
	adNovak
	adIvanov
	adTanaka
	adKemal
	adWeekly
	adMuller
	adPercent
	adBackslash
	adMe
	adGreek
	adNoName
)

func buildParityFixture() *parityFixture {
	f := &parityFixture{subjectID: map[string]int64{}}
	id := int64(0)
	next := func() int64 { id++; return id }
	_ = next

	// A) 130 weekly reports in the INBOX; every third has an All Mail copy
	// with the same global id (before or after the original in row order).
	for i := int64(1); i <= 130; i++ {
		orig := 1000 + 2*i
		date := parityBase - 3600*i
		s := f.subj(fmt.Sprintf("Weekly report %03d", i))
		m := parityMsg{id: orig, subject: s, sender: adWeekly, mailbox: mbInbox, date: date, read: i%2 == 0, global: 2000 + i, flagged: i%7 == 0}
		f.add(m)
		if i%5 == 0 {
			f.attach(orig, fmt.Sprintf("report-%03d.pdf", i))
		}
		if i%3 == 0 {
			c := m
			c.mailbox = mbAllMail
			if i%6 == 0 {
				c.id = orig - 1
			} else {
				c.id = orig + 1
			}
			f.add(c)
		}
	}

	// B) A conversation of 5 messages across the INBOX, Sent Mail and Work
	// INBOX, with an All Mail copy, a Trash member and a deleted member.
	conv := int64(900)
	pf := f.subj("Project Falcon kickoff")
	f.add(parityMsg{id: 2000, subject: pf, sender: adIvan, mailbox: mbInbox, date: parityBase - 100000, read: true, global: 3000, conv: conv})
	f.add(parityMsg{id: 2001, subject: pf, prefix: "Re: ", sender: adMe, mailbox: mbSent, date: parityBase - 99000, read: true, global: 3001, conv: conv})
	f.add(parityMsg{id: 2002, subject: pf, prefix: "Re: ", sender: adIvan, mailbox: mbInbox, date: parityBase - 98000, global: 3002, conv: conv})
	f.add(parityMsg{id: 2003, subject: pf, prefix: "Re: ", sender: adIvan, mailbox: mbAllMail, date: parityBase - 98000, global: 3002, conv: conv}) // copy of 2002
	f.add(parityMsg{id: 2004, subject: pf, prefix: "Fwd: ", sender: adBoss, mailbox: mbWork, date: parityBase - 97000, read: true, global: 3004, conv: conv, flagged: true})
	f.add(parityMsg{id: 2005, subject: pf, prefix: "Re: ", sender: adIvan, mailbox: mbTrash, date: parityBase - 96000, read: true, global: 3005, conv: conv})
	f.add(parityMsg{id: 2006, subject: pf, prefix: "Re: ", sender: adIvan, mailbox: mbInbox, date: parityBase - 95000, read: true, deleted: true, global: 3006, conv: conv})
	f.add(parityMsg{id: 2007, subject: pf, prefix: "Re: ", sender: adMe, mailbox: mbSent, date: parityBase - 94000, read: true, global: 3007, conv: conv})
	f.attach(2001, "falcon-plan.pdf")
	// A big conversation of 105 messages (more than the broker's 100).
	big := f.subj("Big thread")
	for i := int64(0); i < 105; i++ {
		f.add(parityMsg{id: 2100 + i, subject: big, sender: adBoss, mailbox: mbWork, date: parityBase - 200000 - 60*i, read: true, global: 3100 + i, conv: 901})
	}
	// A conversation of one, and a message with no conversation.
	f.add(parityMsg{id: 2300, subject: f.subj("Single note"), sender: adIvan, mailbox: mbInbox, date: parityBase - 300000, read: true, global: 3300, conv: 902})
	f.add(parityMsg{id: 2301, subject: f.subj("Loose note"), sender: adIvan, mailbox: mbInbox, date: parityBase - 301000, read: true, global: 3301, conv: 0})

	// C) Hand-made messages.
	spec := func(id int64, subject string, sender, mailbox int64, off int64, read, flagged bool, summary string, att ...string) {
		m := parityMsg{id: id, subject: f.subj(subject), sender: sender, mailbox: mailbox, date: parityBase - off, read: read, flagged: flagged, global: 5000 + id}
		if summary != "" {
			m.summary = f.summary(summary)
		}
		f.add(m)
		f.attach(id, att...)
	}
	spec(3001, "Échéance d'octobre", adBank, mbInbox, 10, false, true, "the quarterly zebra report is attached", "Facture-Octobre.pdf", "annexe.PDF")
	f.recipients = append(f.recipients, [4]int64{1, 3001, adFriend, 0}, [4]int64{2, 3001, adBoss, 1}, [4]int64{3, 3001, adMe, 2})
	spec(3002, "Save 50% now", adFriend, mbInbox, 20, true, false, "see you at noon")
	spec(3003, "Save 50 now", adFriend, mbInbox, 30, true, false, "")
	spec(3004, "a_b plan", adAB, mbInbox, 40, true, false, "")
	spec(3005, "axb plan", adAXB, mbInbox, 50, true, false, "")
	spec(3006, `path c\d here`, adBackslash, mbInbox, 60, true, true, "")
	spec(3007, "Kūla invoice", adIvan, mbKula, 70, false, false, "ZEBRA crossing ÉTÉ", "Rechnung-Übersicht.PDF")
	spec(3008, "x'; DROP TABLE messages; --", adIvan, mbInbox, 80, true, false, "")
	spec(3009, "СЧЁТ за октябрь", adIvanov, mbInbox, 90, false, false, "Пожалуйста оплатите счёт", "отчёт.xlsx")
	spec(3010, "Τιμολόγιο ΣΑΣ", adGreek, mbInbox, 100, true, false, "")
	spec(3011, "İstanbul İNVOICE", adKemal, mbInbox, 110, true, false, "")
	spec(3012, "Straße ẞ GROSSE", adMuller, mbInbox, 120, true, false, "")
	spec(3013, "Œuvre æther", adNovak, mbInbox, 130, true, false, "")
	spec(3014, "Łódź żółć", adNovak, mbInbox, 140, true, false, "")
	spec(3015, "請求書 10月", adTanaka, mbInbox, 150, false, false, "")
	spec(3016, "Lunch", adIvan, mbWork, 160, true, false, "", "100%_final\\copy.txt")
	spec(3017, "Lunch", adPercent, mbWork, 160, true, false, "") // same second as 3016
	spec(3018, "Lunch plans", adBackslash, mbWork, 170, false, true, "")
	spec(3019, "Lunch in Trash", adIvan, mbTrash, 180, true, false, "")
	spec(3020, "Lunch in Junk", adIvan, mbJunk, 190, true, false, "")
	spec(3021, "Lunch on my Mac", adIvan, mbLocal, 200, true, false, "")
	spec(3022, "Lunch from a removed account", adIvan, mbGone, 210, true, false, "")
	spec(3023, "Lunch in the archive", adIvan, mbArchive, 220, true, false, "")
	spec(3024, "Lunch in Projects", adBoss, mbAlpha, 230, true, false, "")
	spec(3025, "Lunch, sent", adMe, mbWorkSent, 240, true, false, "")
	spec(3026, "Lunch in the deleted items", adIvan, mbDeleted, 250, true, false, "")
	spec(3027, "Lunch at Kula", adIvan, mbKula, 260, true, false, "")
	spec(3028, "Lunch at Kula, all", adIvan, mbKulaAll, 260, true, false, "")
	spec(3029, "Lunch, sent from Gmail", adMe, mbSent, 270, true, false, "")
	// A deleted message that matches everything: never shown.
	f.add(parityMsg{id: 3030, subject: f.subj("Lunch deleted"), sender: adIvan, mailbox: mbInbox, date: parityBase - 280, read: true, deleted: true, global: 5030})
	// Sender in the legacy table only (sender id 9001 is in no addresses row).
	f.add(parityMsg{id: 3031, subject: f.subj("Lunch via sender table"), sender: 9001, mailbox: mbInbox, date: parityBase - 290, read: true, global: 5031})
	// No sender at all, no subject text, a date of 0.
	f.add(parityMsg{id: 3032, subject: 0, sender: 0, mailbox: mbInbox, date: parityBase - 300, read: true, global: 5032})
	f.add(parityMsg{id: 3033, subject: f.subj("Lunch with no sender"), sender: adNoName, mailbox: mbInbox, date: parityBase - 310, read: true, global: 5033})
	// Text cut by the broker: long subject, a multi-byte cut, a long sender name.
	f.add(parityMsg{id: 3034, subject: f.subj("Cutme long subject " + strings.Repeat("x", 1500)), sender: adAXB, mailbox: mbInbox, date: parityBase - 320, read: true, global: 5034})
	f.add(parityMsg{id: 3035, subject: f.subj("Cutme " + strings.Repeat("é", 600)), sender: adAXB, mailbox: mbInbox, date: parityBase - 330, read: true, global: 5035})
	f.add(parityMsg{id: 3036, subject: f.subj("Cutname"), sender: adWeekly + 100, mailbox: mbInbox, date: parityBase - 340, read: true, global: 5036})
	// Old mail on the far side of a date range, and a copy in French All Mail
	// of a message that is also in the ACC-3 INBOX.
	spec(3040, "Ancient lunch", adIvan, mbInbox, 90000000, true, false, "")
	f.add(parityMsg{id: 3041, subject: f.subj("Dejeuner Kula"), sender: adIvan, mailbox: mbKula, date: parityBase - 400, read: true, global: 5041})
	f.add(parityMsg{id: 3042, subject: f.subj("Dejeuner Kula"), sender: adIvan, mailbox: mbKulaAll, date: parityBase - 400, read: true, global: 5041})
	f.add(parityMsg{id: 3043, subject: f.subj("Dejeuner Kula"), sender: adIvan, mailbox: mbKulaAll, date: parityBase - 401, read: true, global: 5043})
	f.add(parityMsg{id: 3044, subject: f.subj("Dejeuner Kula"), sender: adIvan, mailbox: mbSlovak, date: parityBase - 400, read: true, global: 5041})
	f.add(parityMsg{id: 3045, subject: f.subj("Dejeuner Kula"), sender: adIvan, mailbox: mbSlash, date: parityBase - 402, read: true, global: 5045})
	// 40 messages with 7 copies each (one global id in seven mailboxes), the
	// worst case for the "fetch four times the page, then merge" window.
	for g := int64(0); g < 40; g++ {
		subj := f.subj(fmt.Sprintf("Dupe %02d", g))
		for k, mb := range []int64{mbInbox, mbAllMail, mbSent, mbWork, mbWorkSent, mbAlpha, mbArchive} {
			f.add(parityMsg{id: 6000 + g*10 + int64(k), subject: subj, sender: adKemal, mailbox: mb, date: parityBase - 700 - 30*g, read: true, global: 7000 + g})
		}
	}
	// One message with 70 copies in one mailbox: more than the widest window
	// (64 index rows for each message wanted) can merge when one is wanted.
	flood := f.subj("Floodmail")
	for k := int64(0); k < 70; k++ {
		f.add(parityMsg{id: 8000 + k, subject: flood, sender: adKemal, mailbox: mbInbox, date: parityBase - 99000, read: true, global: 7900})
	}
	// Odd letters whose lower case differs between tables: Kelvin sign, Ohm
	// sign, a titlecase digraph, a roman numeral, Georgian Mtavruli, Cherokee,
	// capital sigma, capital eszett, dotted I.
	spec(3050, "tok1 \u212A\u212A tok2 \u2126\u2126 tok3 \u01C5\u01C5 tok4 \u2167\u2167 tok5 \u1C90\u1C91 tok6 \u13A0\u13A1 tok7 \u03A3\u03A3\u03A3 tok8 \u1E9E\u1E9E tok9 \u0130\u0130 tok10 \u00C0\u00C9\u00CE tok11 \u01C4\u01C4", adIvan, mbInbox, 500, true, false, "")
	// Text the index may hold that is not clean: bytes that are not UTF-8, and
	// a NUL in the middle. Fixed up by SQL below.
	spec(3051, "Badbytes", adAXB, mbInbox, 510, true, false, "")
	spec(3052, "Nulbyte", adAXB, mbInbox, 520, true, false, "")
	// No date, all flags NULL, and an id that needs 63 bits.
	spec(3060, "Nodate row", adIvan, mbInbox, 530, true, false, "")
	spec(3061, "Nullflags row", adIvan, mbInbox, 540, true, false, "")
	spec(hugeID, "Hugeid row", adIvan, mbInbox, 550, true, false, "")
	return f
}

// hugeID is a message id that needs 62 bits: it must survive JSON intact.
const hugeID = int64(1) << 62

func (f *parityFixture) write(t *testing.T, path string, coreData bool) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{
		`CREATE TABLE subjects (ROWID INTEGER PRIMARY KEY, subject TEXT)`,
		`CREATE TABLE addresses (ROWID INTEGER PRIMARY KEY, address TEXT, comment TEXT)`,
		`CREATE TABLE mailboxes (ROWID INTEGER PRIMARY KEY, url TEXT)`,
		`CREATE TABLE messages (ROWID INTEGER PRIMARY KEY, subject INTEGER, subject_prefix TEXT, sender INTEGER, mailbox INTEGER, date_received INTEGER, read INTEGER, deleted INTEGER, global_message_id INTEGER, flagged INTEGER, conversation_id INTEGER, summary INTEGER)`,
		`CREATE TABLE summaries (ROWID INTEGER PRIMARY KEY, summary TEXT)`,
		`CREATE TABLE attachments (ROWID INTEGER PRIMARY KEY, message INTEGER, name TEXT)`,
		`CREATE TABLE recipients (ROWID INTEGER PRIMARY KEY, message INTEGER, address INTEGER, type INTEGER, position INTEGER)`,
		`CREATE TABLE sender_addresses (sender INTEGER PRIMARY KEY, address INTEGER)`,
	} {
		exec(q)
	}
	type addr struct {
		id      int
		address string
		comment any
	}
	longName := strings.Repeat("N", 1100)
	for _, a := range []addr{
		{adBank, "info@banque.example", "Banque Générale"},
		{adIvan, "ivan@example.com", "Ivan"},
		{adFriend, "friend@example.com", "Friend Person"},
		{adBoss, "boss@corp.example", "Ana Boss"},
		{adAB, "a_b@example.com", nil},
		{adAXB, "axb@example.com", ""},
		{adNovak, "petr.novak@firma.example", "Petr Novák"},
		{adIvanov, "ivanov@почта.example", "Иван Иванов"},
		{adTanaka, "tanaka@example.jp", "田中 太郎"},
		{adKemal, "kemal@example.com.tr", "İsmail Şahin"},
		{adWeekly, "weekly@reports.example", "Weekly Bot"},
		{adMuller, "gross@example.de", "Müller & Söhne"},
		{adPercent, "percent@example.com", "100% Real"},
		{adBackslash, `back\slash@example.com`, `Back\Slash`},
		{adMe, "me@example.com", "Me"},
		{adGreek, "greek@example.gr", "Σοφία ΣΑΣ"},
		{adNoName, "noname@example.com", nil},
		{adWeekly + 100, "longname@example.com", longName},
	} {
		exec(`INSERT INTO addresses VALUES (?,?,?)`, a.id, a.address, a.comment)
	}
	exec(`INSERT INTO sender_addresses VALUES (9001, ?)`, adIvan)
	for _, mb := range []struct {
		id  int
		url string
	}{
		{mbInbox, "imap://ACC-1/INBOX"},
		{mbAllMail, "imap://ACC-1/%5BGmail%5D/All%20Mail"},
		{mbSent, "imap://ACC-1/%5BGmail%5D/Sent%20Mail"},
		{mbTrash, "imap://ACC-1/Trash"},
		{mbJunk, "imap://ACC-1/Junk"},
		{mbWork, "imap://ACC-2/INBOX"},
		{mbWorkSent, "imap://ACC-2/Sent%20Items"},
		{mbAlpha, "imap://ACC-2/Projects/Alpha"},
		{mbLocal, "local:///Old%20letters"},
		{mbKula, "imap://ACC-3/INBOX"},
		{mbKulaAll, "imap://ACC-3/Tous%20les%20messages"},
		{mbGone, "imap://GONE/INBOX"},
		{mbArchive, "imap://ACC-2/Archive%20%C3%A9t%C3%A9"},
		{mbDeleted, "imap://ACC-2/Deleted%20Items"},
		{mbSlovak, "imap://ACC-3/V%C5%A1etky%20spr%C3%A1vy"},
		{mbSlash, "imap://ACC-3/Folder/"},
	} {
		exec(`INSERT INTO mailboxes VALUES (?,?)`, mb.id, mb.url)
	}
	// Subject id 0 is "no subject row" (NULL join); stored subjects start at 1.
	for i, s := range f.subjects {
		exec(`INSERT INTO subjects VALUES (?,?)`, i+1, s)
	}
	for i, s := range f.summaries {
		exec(`INSERT INTO summaries VALUES (?,?)`, i+1, s)
	}
	shift := int64(0)
	if coreData {
		shift = coreDataEpochShift
	}
	for _, m := range f.msgs {
		var subject, summary, conv any
		if m.subject != 0 {
			subject = m.subject
		}
		if m.summary != 0 {
			summary = m.summary
		}
		if m.conv != 0 {
			conv = m.conv
		}
		var prefix any
		if m.prefix != "" {
			prefix = m.prefix
		}
		var sender any
		if m.sender != 0 {
			sender = m.sender
		}
		exec(`INSERT INTO messages VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, m.id, subject, prefix, sender, m.mailbox, m.date-shift, b2i(m.read), b2i(m.deleted), m.global, b2i(m.flagged), conv, summary)
	}
	exec(`UPDATE subjects SET subject = CAST(X'6275676F66FF676F' AS TEXT) WHERE subject = 'Badbytes'`)
	exec(`UPDATE subjects SET subject = CAST(X'6E756C0061626364' AS TEXT) WHERE subject = 'Nulbyte'`)
	exec(`UPDATE messages SET date_received = NULL WHERE ROWID = 3060`)
	exec(`UPDATE messages SET read = NULL, flagged = NULL, deleted = NULL, global_message_id = NULL WHERE ROWID = 3061`)
	exec(`UPDATE messages SET conversation_id = 777 WHERE ROWID = ?`, hugeID)
	// Message 2301 has a NULL conversation (not 0): the two ways of "none".
	exec(`UPDATE messages SET conversation_id = NULL WHERE ROWID = 2301`)
	for i, a := range f.attachments {
		exec(`INSERT INTO attachments VALUES (?,?,?)`, i+1, a[0], a[1])
	}
	for i, r := range f.recipients {
		exec(`INSERT INTO recipients VALUES (?,?,?,?,?)`, 100+i, r[1], r[2], r[3], i)
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// parityServer is the Rust broker's real server loop on a temp folder.
type parityServer struct {
	socket string
	index  string
	cmd    *exec.Cmd
}

func startParityServer(t *testing.T, bin string, fx *parityFixture, coreData bool) *parityServer {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "xbp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	// The broker refuses a system folder with a link anywhere in its path,
	// and on a Mac /tmp is one.
	if root, err = filepath.EvalSymlinks(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	data := filepath.Join(home, "Library", "Mail", "V10", "MailData")
	old := filepath.Join(home, "Library", "Mail", "V9", "MailData")
	sys := filepath.Join(root, "sys")
	for _, d := range []string{data, old, sys} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	index := filepath.Join(data, "Envelope Index")
	fx.write(t, index, coreData)
	// An older V9 index that must not be used.
	odb, err := sql.Open("sqlite", "file:"+filepath.Join(old, "Envelope Index"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := odb.Exec(`CREATE TABLE unrelated (x)`); err != nil {
		t.Fatal(err)
	}
	odb.Close()
	for name, body := range map[string]string{
		"channels.toml": paritySystemRegistry,
		"state.json":    `{"version":1,"switches":{}}`,
	} {
		if err := os.WriteFile(filepath.Join(sys, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// SQLite may leave a journal; the server must see a plain file.
	for _, e := range []string{"-wal", "-shm", "-journal"} {
		os.Remove(index + e)
	}

	cmd := exec.Command(bin, home, sys, fmt.Sprint(os.Getuid()), "--full")
	cmd.Env = []string{}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Only the process this test started, by its PID.
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ready := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(out).ReadString('\n')
		ready <- strings.TrimSpace(line)
	}()
	select {
	case line := <-ready:
		if line != "ready" {
			t.Fatalf("test_server said %q (stderr: %s)", line, stderr.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("test_server did not become ready (stderr: %s)", stderr.String())
	}
	return &parityServer{socket: filepath.Join(home, filepath.FromSlash(BrokerSocketDir), BrokerSocketName), index: index, cmd: cmd}
}

type parityQuery struct {
	name   string
	q      SearchQuery
	cannot string // set when the broker's rules refuse the query; the reason
	// bad is set when both engines must refuse as a bad search.
	bad bool
	// tooMany is set when both engines must refuse with ErrTooManyCopies.
	tooMany bool
}

func parityQueries() []parityQuery {
	day := func(off int64) *time.Time { t := time.Unix(parityBase-off, 0).UTC(); return &t }
	nine := []string{"aa", "bb", "cc", "dd", "ee", "ff", "gg", "hh", "ii"}
	var qs []parityQuery
	add := func(name string, q SearchQuery) { qs = append(qs, parityQuery{name: name, q: q}) }
	cannot := func(name, why string, q SearchQuery) { qs = append(qs, parityQuery{name: name, q: q, cannot: why}) }

	// Subject filters: folding, case, literals.
	add("subject invoice", SearchQuery{SubjectContains: "invoice"})
	add("subject echeance folded", SearchQuery{SubjectContains: "echeance"})
	add("subject upper accents", SearchQuery{SubjectContains: "ÉCHÉANCE d'OCTOBRE"})
	add("subject percent literal", SearchQuery{SubjectContains: "50%"})
	add("subject 50 now", SearchQuery{SubjectContains: "50 now"})
	add("subject underscore literal", SearchQuery{SubjectContains: "a_b"})
	add("subject backslash literal", SearchQuery{SubjectContains: `c\d`})
	add("subject injection text", SearchQuery{SubjectContains: "drop table"})
	add("subject quote", SearchQuery{SubjectContains: "x'; drop"})
	add("subject kula macron", SearchQuery{SubjectContains: "kula"})
	add("subject cyrillic upper", SearchQuery{SubjectContains: "СЧЁТ"})
	add("subject cyrillic lower", SearchQuery{SubjectContains: "счёт"})
	add("subject greek sigma", SearchQuery{SubjectContains: "σασ"})
	add("subject greek upper", SearchQuery{SubjectContains: "ΤΙΜΟΛΌΓΙΟ"})
	add("subject turkish dotted I", SearchQuery{SubjectContains: "istanbul"})
	add("subject turkish upper", SearchQuery{SubjectContains: "İNVOİCE"})
	add("subject eszett", SearchQuery{SubjectContains: "strasse"})
	add("subject capital eszett", SearchQuery{SubjectContains: "GROSSE"})
	add("subject oe ligature", SearchQuery{SubjectContains: "oeuvre aether"})
	add("subject polish", SearchQuery{SubjectContains: "lodz zolc"})
	add("subject japanese", SearchQuery{SubjectContains: "請求書"})
	add("subject lunch", SearchQuery{SubjectContains: "lunch"})
	// Sender filters.
	add("sender banque", SearchQuery{SenderContains: "banque"})
	add("sender accent name", SearchQuery{SenderContains: "générale"})
	add("sender ivan", SearchQuery{SenderContains: "ivan"})
	add("sender novak", SearchQuery{SenderContains: "novak"})
	add("sender muller", SearchQuery{SenderContains: "MÜLLER"})
	add("sender percent name", SearchQuery{SenderContains: "100%"})
	add("sender backslash", SearchQuery{SenderContains: `back\slash`})
	add("sender underscore", SearchQuery{SenderContains: "a_b@"})
	add("sender cyrillic", SearchQuery{SenderContains: "иван"})
	add("sender japanese name", SearchQuery{SenderContains: "田中"})
	add("sender via sender table", SearchQuery{SenderContains: "ivan", SubjectContains: "via sender"})
	add("sender no name", SearchQuery{SenderContains: "noname"})
	// Recipients, files, words.
	add("to friend", SearchQuery{To: "friend"})
	add("cc boss", SearchQuery{Cc: "boss"})
	add("to boss is any type", SearchQuery{To: "boss"})
	add("to bcc recipient", SearchQuery{To: "me@"})
	add("cc friend is empty", SearchQuery{Cc: "friend"})
	add("to display name", SearchQuery{To: "ana boss"})
	add("to and cc", SearchQuery{To: "friend", Cc: "boss"})
	add("filename pdf", SearchQuery{Filename: "pdf"})
	add("filename facture", SearchQuery{Filename: "facture"})
	add("filename folded", SearchQuery{Filename: "ubersicht"})
	add("filename cyrillic", SearchQuery{Filename: "отчёт"})
	add("filename literals", SearchQuery{Filename: `100%_final\copy`})
	add("words summary", SearchQuery{Words: []string{"zebra"}})
	add("words two", SearchQuery{Words: []string{"zebra", "quarterly"}})
	add("words noon", SearchQuery{Words: []string{"noon"}})
	add("words sender", SearchQuery{Words: []string{"banque"}})
	add("words subject", SearchQuery{Words: []string{"lunch"}})
	add("words folded summary", SearchQuery{Words: []string{"ÉTÉ"}})
	add("words cyrillic", SearchQuery{Words: []string{"счёт"}})
	add("words eight", SearchQuery{Words: []string{"aa", "bb", "cc", "dd", "ee", "ff", "gg", "hh"}})
	add("words and subject", SearchQuery{Words: []string{"zebra"}, SubjectContains: "invoice"})
	// Flags and attachments.
	add("weekly unread", SearchQuery{SubjectContains: "weekly", UnreadOnly: true, Limit: 50})
	add("weekly read", SearchQuery{SubjectContains: "weekly", ReadOnly: true, Limit: 50})
	add("weekly flagged", SearchQuery{SubjectContains: "weekly", FlaggedOnly: true, Limit: 50})
	add("weekly attachment", SearchQuery{SubjectContains: "weekly", HasAttachment: true, Limit: 50})
	add("weekly unread flagged attachment", SearchQuery{SubjectContains: "weekly", UnreadOnly: true, FlaggedOnly: true, HasAttachment: true})
	add("weekly unread and read", SearchQuery{SubjectContains: "weekly", UnreadOnly: true, ReadOnly: true})
	add("attachment with sender", SearchQuery{SenderContains: "ivan", HasAttachment: true})
	add("flagged lunch", SearchQuery{SubjectContains: "lunch", FlaggedOnly: true})
	// Dates, edges included.
	add("dates both sides", SearchQuery{SubjectContains: "lunch", DateFrom: day(260), DateTo: day(160)})
	add("date from only", SearchQuery{SubjectContains: "lunch", DateFrom: day(200)})
	add("date to only", SearchQuery{SubjectContains: "lunch", DateTo: day(200)})
	add("date exact second", SearchQuery{SubjectContains: "lunch", DateFrom: day(160), DateTo: day(160)})
	add("date before everything", SearchQuery{SubjectContains: "lunch", DateTo: day(100000000)})
	add("date window weekly", SearchQuery{SubjectContains: "weekly", DateFrom: day(36000), DateTo: day(7200), Limit: 50})
	add("date with a fraction", SearchQuery{SubjectContains: "lunch", DateFrom: func() *time.Time { t := time.Unix(parityBase-200, 999_000_000).UTC(); return &t }()})
	// Scope: account, mailbox, trash, junk.
	add("account google", SearchQuery{SubjectContains: "lunch", Account: "google"})
	add("account work inbox", SearchQuery{SubjectContains: "lunch", Account: "Work", Mailbox: "inbox"})
	add("mailbox sent substring", SearchQuery{SubjectContains: "lunch", Mailbox: "sent"})
	add("mailbox exact all mail path", SearchQuery{SubjectContains: "weekly report", Mailbox: "[Gmail]/All Mail", MailboxExact: true, Limit: 50})
	add("mailbox trash by name", SearchQuery{SubjectContains: "lunch", Mailbox: "trash"})
	add("mailbox junk by name", SearchQuery{SubjectContains: "lunch", Mailbox: "junk"})
	add("mailbox deleted items by name", SearchQuery{SubjectContains: "lunch", Mailbox: "deleted items"})
	add("mailbox accent folded", SearchQuery{SubjectContains: "lunch", Mailbox: "archive ete"})
	add("mailbox nested path", SearchQuery{SubjectContains: "lunch", Mailbox: "projects/alpha", MailboxExact: true})
	add("account kula", SearchQuery{SubjectContains: "lunch", Account: "KULA"})
	add("account local", SearchQuery{SubjectContains: "lunch", Account: "local"})
	add("mailbox all mail", SearchQuery{SubjectContains: "weekly report 00", Mailbox: "all mail"})
	add("mailbox french all mail", SearchQuery{SubjectContains: "dejeuner", Mailbox: "tous les messages", Account: "Kūla"})
	add("french all mail copy preferred real folder", SearchQuery{SubjectContains: "dejeuner"})
	add("mailbox slovak all mail", SearchQuery{SubjectContains: "dejeuner", Mailbox: "vsetky spravy"})
	add("mailbox with a trailing slash", SearchQuery{SubjectContains: "dejeuner", Mailbox: "folder", MailboxExact: true})
	add("mailbox matches nothing", SearchQuery{SubjectContains: "lunch", Mailbox: "no such folder"})
	for _, tok := range []string{"kk", "ωω", "ǆǆ", "ⅷⅷ", "აბ", "ꭰꭱ", "σσσ", "ßß", "ii", "àéî", "ǆǆ", "ΣΣΣ", "ẞẞ", "KK", "ᲐᲑ", "ǅǅ"} {
		add("odd letters "+tok, SearchQuery{SubjectContains: tok})
	}
	add("bytes that are not utf-8", SearchQuery{SubjectContains: "bugof"})
	add("bytes that are not utf-8 by tail", SearchQuery{SubjectContains: "go", Limit: 3, Ascending: true, DateFrom: day(525), DateTo: day(505), SenderContains: "axb"})
	add("a NUL in the subject", SearchQuery{SubjectContains: "nul"})
	add("a row with no date", SearchQuery{SubjectContains: "nodate"})
	add("a row with no flags", SearchQuery{SubjectContains: "nullflags"})
	add("a row with a 62 bit id", SearchQuery{SubjectContains: "hugeid"})
	for _, p := range [][2]int{{50, 0}, {30, 20}, {120, 0}, {200, 0}, {60, 0}, {10, 0}} {
		add(fmt.Sprintf("many copies limit %d offset %d", p[0], p[1]), SearchQuery{SubjectContains: "dupe", Limit: p[0], Offset: p[1]})
		add(fmt.Sprintf("many copies ascending limit %d offset %d", p[0], p[1]), SearchQuery{SubjectContains: "dupe", Limit: p[0], Offset: p[1], Ascending: true})
	}
	qs = append(qs, parityQuery{name: "70 copies of the one message wanted", q: SearchQuery{SubjectContains: "floodmail", Limit: 1}, tooMany: true})
	add("70 copies, three wanted", SearchQuery{SubjectContains: "floodmail", Limit: 3})
	add("everything lunch ascending", SearchQuery{SubjectContains: "lunch", Ascending: true, Limit: 50})
	add("scan limit is ignored", SearchQuery{SubjectContains: "lunch", ScanLimit: 3})
	qs = append(qs, parityQuery{name: "unknown account", q: SearchQuery{SubjectContains: "lunch", Account: "Nope"}, bad: true})
	// Paging at the edges, both directions.
	for _, asc := range []bool{false, true} {
		dir := map[bool]string{false: "desc", true: "asc"}[asc]
		for _, p := range [][2]int{{1, 0}, {50, 0}, {0, 0}, {10, 49}, {1, 49}, {50, 49}, {50, 50}, {50, 100}, {50, 125}, {50, 450}, {1, 450}, {120, 0}, {120, 30}, {200, 0}, {200, 300}} {
			add(fmt.Sprintf("paging %s limit %d offset %d", dir, p[0], p[1]), SearchQuery{SubjectContains: "weekly report", Limit: p[0], Offset: p[1], Ascending: asc})
		}
	}
	add("paging with a negative offset", SearchQuery{SubjectContains: "weekly report", Limit: 5, Offset: -3})
	add("paging limit above 200", SearchQuery{SubjectContains: "weekly", Limit: 900})
	add("paging mixed filters", SearchQuery{SenderContains: "weekly", UnreadOnly: true, HasAttachment: true, Limit: 7, Offset: 3})
	add("paging all accounts lunch limit 5", SearchQuery{SubjectContains: "lunch", Limit: 5, Offset: 5})

	// Deliberate broker rules: refused, never answered differently.
	// No text filter: the broker serves a flag with a date window of at most
	// 31 days (0.2.0), and the index engine must give the same rows.
	add("unread in a week", SearchQuery{UnreadOnly: true, DateFrom: day(7 * 86400), DateTo: day(0)})
	add("flagged in 31 days", SearchQuery{FlaggedOnly: true, DateFrom: day(31 * 86400), DateTo: day(0)})
	add("with an attachment in ten days", SearchQuery{HasAttachment: true, DateFrom: day(10 * 86400), DateTo: day(0)})
	add("read in two days, one account", SearchQuery{ReadOnly: true, Account: "Work", DateFrom: day(2 * 86400), DateTo: day(0)})
	add("unread in an hour, page 2", SearchQuery{UnreadOnly: true, DateFrom: day(40 * 3600), DateTo: day(0), Limit: 10, Offset: 10})
	cannot("a flag with 32 days", "at most 31 days", SearchQuery{UnreadOnly: true, DateFrom: day(32 * 86400), DateTo: day(0)})
	cannot("a flag that ends before it starts", "before the start", SearchQuery{UnreadOnly: true, DateFrom: day(0), DateTo: day(86400)})
	cannot("no text filter", "text filter", SearchQuery{Limit: 20})
	cannot("only unread", "text filter", SearchQuery{UnreadOnly: true})
	cannot("only flagged", "text filter", SearchQuery{FlaggedOnly: true})
	cannot("only dates", "text filter", SearchQuery{DateFrom: day(1000)})
	cannot("only attachment flag", "text filter", SearchQuery{HasAttachment: true})
	cannot("only account", "text filter", SearchQuery{Account: "Work"})
	cannot("one letter subject", "2 letters", SearchQuery{SubjectContains: "l"})
	cannot("one letter sender", "2 letters", SearchQuery{SenderContains: "é"})
	cannot("one letter word", "2 letters", SearchQuery{Words: []string{"z"}})
	cannot("punctuation word", "2 letters", SearchQuery{Words: []string{"--"}})
	cannot("201 byte subject", "200 bytes", SearchQuery{SubjectContains: strings.Repeat("l", 201)})
	cannot("nine words", "8 words", SearchQuery{Words: nine})
	cannot("101 byte word", "100 bytes", SearchQuery{Words: []string{strings.Repeat("w", 101)}})
	cannot("offset 451", "after row", SearchQuery{SubjectContains: "weekly", Offset: 451})
	cannot("page past row 500", "row 500", SearchQuery{SubjectContains: "weekly", Offset: 301, Limit: 200})
	return qs
}

func sameMessage(a, b MessageSummary) bool {
	return a.ID == b.ID && a.Subject == b.Subject && a.Sender == b.Sender && a.Date.Equal(b.Date) &&
		a.Read == b.Read && a.Mailbox == b.Mailbox && a.Account == b.Account &&
		a.Flagged == b.Flagged && a.HasAttachment == b.HasAttachment
}

// diffResults says how two results differ, or "" when they are the same.
func diffResults(goRes, brRes SearchResult) string {
	var d []string
	if goRes.Engine != brRes.Engine {
		d = append(d, fmt.Sprintf("Engine %q vs %q", goRes.Engine, brRes.Engine))
	}
	if goRes.More != brRes.More {
		d = append(d, fmt.Sprintf("More %v vs %v", goRes.More, brRes.More))
	}
	if goRes.Scanned != brRes.Scanned || goRes.MailboxSize != brRes.MailboxSize || goRes.Truncated != brRes.Truncated || goRes.Fallback != brRes.Fallback {
		d = append(d, fmt.Sprintf("paging fields %+v vs %+v", goRes, brRes))
	}
	if len(goRes.Messages) != len(brRes.Messages) {
		d = append(d, fmt.Sprintf("%d rows vs %d rows", len(goRes.Messages), len(brRes.Messages)))
	}
	for i := 0; i < len(goRes.Messages) && i < len(brRes.Messages); i++ {
		if !sameMessage(goRes.Messages[i], brRes.Messages[i]) {
			d = append(d, fmt.Sprintf("row %d:\n   index  %+v\n   broker %+v", i, goRes.Messages[i], brRes.Messages[i]))
			if len(d) > 4 {
				break
			}
		}
	}
	return strings.Join(d, "\n")
}

// parityRules names the searches where the broker differs from the index
// engine on purpose. The function turns the index engine's result into what
// the broker must return, and the comparison is then exact. A search listed
// here must really differ: when both engines agree, the test fails and says
// to remove the entry.
var parityRules = map[string]func(SearchResult) SearchResult{
	"bytes that are not utf-8":         validText,
	"bytes that are not utf-8 by tail": validText,
}

// validText is the broker's rule for text (docs/BROKER.md of the XCOM repo): a
// reply is JSON, so a byte that is not valid UTF-8 comes back as U+FFFD. The
// index engine hands the byte on as it is (index.go Search scans the column
// into a Go string), and this tool's own JSON output replaces it later.
func validText(r SearchResult) SearchResult {
	out := r
	out.Messages = append([]MessageSummary(nil), r.Messages...)
	for i := range out.Messages {
		out.Messages[i].Subject = strings.ToValidUTF8(out.Messages[i].Subject, "\uFFFD")
		out.Messages[i].Sender = strings.ToValidUTF8(out.Messages[i].Sender, "\uFFFD")
	}
	return out
}

func TestBrokerParity(t *testing.T) {
	bin := os.Getenv(parityServerEnv)
	if bin == "" {
		t.Skip(parityServerEnv + " is not set")
	}
	for _, coreData := range []bool{true, false} {
		t.Run(fmt.Sprintf("core_data_epoch=%v", coreData), func(t *testing.T) {
			runParity(t, bin, coreData)
		})
	}
}

func runParity(t *testing.T, bin string, coreData bool) {
	fx := buildParityFixture()
	srv := startParityServer(t, bin, fx, coreData)
	ctx := context.Background()
	goEng := NewIndexEngine(srv.index, parityAccounts)
	brEng := NewBrokerEngine(srv.socket, BrokerChannelCLI, parityAccounts)

	queries := parityQueries()
	if len(queries) < 40 {
		t.Fatalf("only %d queries", len(queries))
	}
	compared := 0
	for _, pq := range queries {
		pq := pq
		t.Run("search/"+pq.name, func(t *testing.T) {
			goRes, goErr := goEng.Search(ctx, pq.q)
			brRes, brErr := brEng.Search(ctx, pq.q)
			if rule, ok := parityRules[pq.name]; ok {
				// A deliberate difference: it must exist, and it must be
				// exactly the one the rule describes.
				if goErr != nil || brErr != nil {
					t.Fatalf("errors: index %v, broker %v", goErr, brErr)
				}
				if diffResults(goRes, brRes) == "" {
					t.Fatalf("the two engines agree: remove %q from parityRules", pq.name)
				}
				if d := diffResults(rule(goRes), brRes); d != "" {
					t.Fatalf("results differ beyond the rule:\n%s", d)
				}
				if len(brRes.Messages) == 0 {
					t.Fatal("the rule was checked on no rows")
				}
				compared++
				return
			}
			switch {
			case pq.bad:
				if !errors.Is(goErr, ErrBadSearch) || !errors.Is(brErr, ErrBadSearch) {
					t.Fatalf("both must be a bad search: index %v, broker %v", goErr, brErr)
				}
			case pq.tooMany:
				if !errors.Is(goErr, ErrTooManyCopies) || !errors.Is(brErr, ErrTooManyCopies) {
					t.Fatalf("both must refuse for too many copies: index %v, broker %v", goErr, brErr)
				}
			case pq.cannot != "":
				if goErr != nil {
					t.Fatalf("the index engine must answer: %v", goErr)
				}
				var c ErrBrokerCannot
				if !errors.As(brErr, &c) || !strings.Contains(c.Reason, pq.cannot) {
					t.Fatalf("broker engine must say cannot (%q): %v", pq.cannot, brErr)
				}
			default:
				if goErr != nil || brErr != nil {
					t.Fatalf("errors: index %v, broker %v", goErr, brErr)
				}
				if d := diffResults(goRes, brRes); d != "" {
					t.Fatalf("results differ:\n%s", d)
				}
				compared++
				t.Logf("%d rows, more=%v", len(goRes.Messages), goRes.More)
				if pq.name == "a NUL in the subject" {
					t.Logf("index %q broker %q", goRes.Messages[0].Subject, brRes.Messages[0].Subject)
				}
			}
		})
	}
	if compared < 40 {
		t.Errorf("only %d queries were compared row by row", compared)
	}

	// A search that matches nothing and one that matches rows must both have
	// been exercised: the comparison is not between two empty lists.
	if r, err := goEng.Search(ctx, SearchQuery{SubjectContains: "weekly report", Limit: 50}); err != nil || len(r.Messages) != 50 || !r.More {
		t.Fatalf("fixture check: %d rows, more=%v, %v", len(r.Messages), r.More, err)
	}

	t.Run("fixture has what the spec asks for", func(t *testing.T) {
		db, err := sql.Open("sqlite", "file:"+srv.index+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var n int
		db.QueryRow(`SELECT COUNT(*) FROM messages WHERE subject IN (SELECT ROWID FROM subjects WHERE subject LIKE 'Weekly report%')`).Scan(&n)
		if n < 60 {
			t.Fatalf("only %d matching rows for paging", n)
		}
		db.QueryRow(`SELECT COUNT(*) FROM messages WHERE conversation_id = 900`).Scan(&n)
		if n < 4 {
			t.Fatalf("conversation of %d", n)
		}
		db.QueryRow(`SELECT COUNT(DISTINCT mailbox) FROM messages WHERE conversation_id = 900 AND deleted = 0`).Scan(&n)
		if n < 2 {
			t.Fatalf("conversation across %d mailboxes", n)
		}
	})

	// Thread: the same messages in the same order.
	for _, tc := range []struct {
		id     string
		cannot bool   // a conversation of more than 100: the broker refuses
		errs   string // both fail; the broker's refusal code
	}{
		{id: "2000"}, {id: "2001"}, {id: "2002"}, {id: "2003"}, {id: "2004"}, {id: "2007"},
		{id: "2005"}, // the Trash member: the conversation is the same
		{id: "2300"}, // a conversation of one
		{id: "2100", cannot: true}, {id: "2150", cannot: true},
		{id: "4611686018427387904"},       // a 62 bit id
		{id: "2301", errs: "unavailable"}, // no conversation
		{id: "999999", errs: "bad_request"},
		{id: " 2000 "},
	} {
		tc := tc
		t.Run("thread/"+tc.id, func(t *testing.T) {
			goRes, goErr := goEng.Thread(ctx, tc.id)
			brRes, brErr := brEng.Thread(ctx, tc.id)
			switch {
			case tc.errs != "":
				var r ErrBrokerRefused
				if goErr == nil || !errors.As(brErr, &r) || r.Code != tc.errs {
					t.Fatalf("both must fail (broker code %s): index %v, broker %v", tc.errs, goErr, brErr)
				}
			case tc.cannot:
				var c ErrBrokerCannot
				if goErr != nil || len(goRes.Messages) != 105 || !errors.As(brErr, &c) {
					t.Fatalf("index %d rows %v; broker must say cannot: %v", len(goRes.Messages), goErr, brErr)
				}
			default:
				if goErr != nil || brErr != nil {
					t.Fatalf("errors: index %v, broker %v", goErr, brErr)
				}
				if len(goRes.Messages) == 0 {
					t.Fatal("an empty conversation proves nothing")
				}
				if d := diffResults(goRes, brRes); d != "" {
					t.Fatalf("threads differ:\n%s", d)
				}
			}
		})
	}
	t.Run("thread of a bad id", func(t *testing.T) {
		_, goErr := goEng.Thread(ctx, "abc")
		_, brErr := brEng.Thread(ctx, "abc")
		if goErr == nil || brErr == nil || goErr.Error() != brErr.Error() {
			t.Fatalf("index %v, broker %v", goErr, brErr)
		}
	})

	// Ref: the same reference, or both fail.
	for _, tc := range []struct {
		id   string
		both string // "" when both answer; else the broker's refusal code
	}{
		{id: "1002"}, {id: "1006"}, {id: "1007"}, {id: "1011"}, {id: "1012"}, // INBOX and All Mail copies
		{id: "2005"}, {id: "3019"}, {id: "3020"}, {id: "3021"}, {id: "3024"}, {id: "3041"}, {id: "3042"}, {id: "3023"},
		{id: "4611686018427387904"}, {id: "3022", both: ""}, // a removed account: the same error text
		{id: "424242", both: "bad_request"},
	} {
		tc := tc
		t.Run("ref/"+tc.id, func(t *testing.T) {
			goRef, goErr := goEng.Ref(ctx, tc.id)
			brRef, brErr := brEng.Ref(ctx, tc.id)
			if tc.both != "" {
				var r ErrBrokerRefused
				if goErr == nil || !errors.As(brErr, &r) || r.Code != tc.both {
					t.Fatalf("both must fail: index %v, broker %v", goErr, brErr)
				}
				return
			}
			if (goErr == nil) != (brErr == nil) || (goErr != nil && goErr.Error() != brErr.Error()) {
				t.Fatalf("index %q %v, broker %q %v", goRef, goErr, brRef, brErr)
			}
			if goRef != brRef {
				t.Fatalf("refs differ: index %q, broker %q", goRef, brRef)
			}
		})
	}

	paritySource(t, ctx, srv, fx, goEng, brEng)

	// Deliberate rule: the broker cuts a text field at 1024 bytes on a
	// character boundary. The index engine does not.
	t.Run("cut at 1024 bytes", func(t *testing.T) {
		for _, q := range []SearchQuery{{SubjectContains: "cutme long subject"}, {SubjectContains: "cutme"}, {SubjectContains: "cutname"}} {
			goRes, goErr := goEng.Search(ctx, q)
			brRes, brErr := brEng.Search(ctx, q)
			if goErr != nil || brErr != nil || len(goRes.Messages) != len(brRes.Messages) || len(goRes.Messages) == 0 {
				t.Fatalf("%+v: %v %v", q, goErr, brErr)
			}
			cut := 0
			for i := range goRes.Messages {
				g, b := goRes.Messages[i], brRes.Messages[i]
				if g.ID != b.ID {
					t.Fatalf("ids differ")
				}
				if sameMessage(g, b) {
					continue
				}
				cut++
				// Only the long fields may differ, and only by the cut.
				g2, b2 := g, b
				g2.Subject, b2.Subject = brCut(g.Subject), b.Subject
				g2.Sender, b2.Sender = brCutSender(g.Sender), b.Sender
				if !sameMessage(g2, b2) {
					t.Fatalf("a difference beyond the cut:\n index  %+v\n broker %+v", g, b)
				}
				if !utf8.ValidString(b.Subject) || !utf8.ValidString(b.Sender) {
					t.Fatal("cut inside a character")
				}
			}
			if cut == 0 {
				t.Fatalf("%+v: the fixture has no long text for this query", q)
			}
		}
	})
}

// brCut is the broker's rule for a text field: at most 1024 bytes, cut on a
// character boundary.
func brCut(s string) string {
	if len(s) <= 1024 {
		return s
	}
	i := 1024
	for !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

// brCutSender cuts the name and the address of "name <address>" separately,
// as the broker returns them as two fields.
func brCutSender(s string) string {
	if i := strings.LastIndex(s, " <"); i >= 0 && strings.HasSuffix(s, ">") {
		return brCut(s[:i]) + " <" + brCut(s[i+2:len(s)-1]) + ">"
	}
	return brCut(s)
}

// --- mail.source against the real broker ----------------------------------

// parityStore is the store folder Mail keeps inside a mailbox folder.
const parityStore = "0A1B2C3D-0000-4000-8000-00000000AAAA"

// parityHome is the home folder the test server was started on.
func parityHome(srv *parityServer) string {
	p := srv.index // <home>/Library/Mail/V10/MailData/Envelope Index
	for i := 0; i < 5; i++ {
		p = filepath.Dir(p)
	}
	return p
}

// parityMessagesDir is where Mail keeps the message files of one mailbox for
// message id: one folder per digit of the id without its last three digits,
// lowest digit first.
func parityMessagesDir(home, account string, levels []string, id int64) string {
	dir := filepath.Join(home, "Library", "Mail", "V10", account)
	for _, l := range levels {
		dir = filepath.Join(dir, l+".mbox")
	}
	dir = filepath.Join(dir, parityStore, "Data")
	if th := id / 1000; th > 0 {
		digits := strconv.FormatInt(th, 10)
		for i := len(digits) - 1; i >= 0; i-- {
			dir = filepath.Join(dir, string(digits[i]))
		}
	}
	return filepath.Join(dir, "Messages")
}

// writeEmlx writes a message file as Mail does: the byte count, the message,
// then a property list. It returns the file's path.
func writeEmlx(t *testing.T, home, account string, levels []string, id int64, msg []byte, partial bool) string {
	t.Helper()
	dir := parityMessagesDir(home, account, levels, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("%d.emlx", id)
	if partial {
		name = fmt.Sprintf("%d.partial.emlx", id)
	}
	body := append([]byte(fmt.Sprintf("%d\n", len(msg))), msg...)
	body = append(body, []byte("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<plist version=\"1.0\"><dict><key>flags</key><integer>1</integer></dict></plist>\n")...)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// paritySource reads emails through the Go client from the Rust broker's real
// server loop, on message files laid out as Mail lays them out. All content is
// invented.
func paritySource(t *testing.T, ctx context.Context, srv *parityServer, fx *parityFixture, goEng *IndexEngine, brEng *BrokerEngine) {
	home := parityHome(srv)
	byID := map[int64]parityMsg{}
	for _, m := range fx.msgs {
		byID[m.id] = m
	}
	// An email in ISO-8859-1 sent as 8 bit, with an encoded subject: bytes
	// that are not UTF-8 must arrive as they are.
	latin := []byte("From: =?iso-8859-1?Q?Banque_G=E9n=E9rale?= <info@banque.example>\r\nTo: me@x.example\r\nSubject: =?utf-8?B?w4ljaMOpYW5jZQ==?=\r\nMessage-Id: <parity.1@x.example>\r\nContent-Type: text/plain; charset=iso-8859-1\r\nContent-Transfer-Encoding: 8bit\r\n\r\nL'\xe9ch\xe9ance est le 3 d\xe9cembre.\r\n")
	plain := []byte("From: a@x.example\r\nSubject: plain\r\nContent-Type: text/plain\r\n\r\nhello\r\n")

	type where struct {
		account string
		levels  []string
		url     string
		ref     string // "" when the account is gone
	}
	places := map[int64]where{
		1002: {"ACC-1", []string{"INBOX"}, "imap://ACC-1/INBOX", encodeMessageRef("Google", "INBOX", "1002")},
		1007: {"ACC-1", []string{"[Gmail]", "All Mail"}, "imap://ACC-1/%5BGmail%5D/All%20Mail", encodeMessageRef("Google", "All Mail", "1007")},
		3024: {"ACC-2", []string{"Projects", "Alpha"}, "imap://ACC-2/Projects/Alpha", encodeMessageRef("Work", "Alpha", "3024")},
		3023: {"ACC-2", []string{"Archive \u00e9t\u00e9"}, "imap://ACC-2/Archive%20%C3%A9t%C3%A9", encodeMessageRef("Work", "Archive \u00e9t\u00e9", "3023")},
	}
	for id, w := range places {
		id, w := id, w
		t.Run(fmt.Sprintf("source/%d", id), func(t *testing.T) {
			writeEmlx(t, home, w.account, w.levels, id, latin, false)
			src, err := brEng.Source(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			m := byID[id]
			if !bytes.Equal(src.Data, latin) || src.Size != int64(len(latin)) || src.Truncated || src.Partial {
				t.Fatalf("the bytes differ: %d of %d, truncated=%v partial=%v", len(src.Data), len(latin), src.Truncated, src.Partial)
			}
			if src.Mailbox != m.mailbox || src.MailboxURL != w.url || src.Date != m.date || src.Read != m.read || src.Flagged != m.flagged {
				t.Fatalf("index facts: %+v, fixture %+v", src, m)
			}
			msg, err := brEng.Message(ctx, strconv.FormatInt(id, 10), true)
			if err != nil {
				t.Fatal(err)
			}
			// The reference is the one both engines give for the id.
			goRef, goErr := goEng.Ref(ctx, strconv.FormatInt(id, 10))
			brRef, brErr := brEng.Ref(ctx, strconv.FormatInt(id, 10))
			if goErr != nil || brErr != nil || msg.ID != goRef || msg.ID != brRef || msg.ID != w.ref {
				t.Fatalf("ref: message %q, index %q %v, broker %q %v, want %q", msg.ID, goRef, goErr, brRef, brErr, w.ref)
			}
			if msg.Subject != "\u00c9ch\u00e9ance" || msg.Sender != "Banque G\u00e9n\u00e9rale <info@banque.example>" || msg.Body != "L'\u00e9ch\u00e9ance est le 3 d\u00e9cembre.\n" {
				t.Fatalf("%+v", msg)
			}
			if !msg.Date.Equal(time.Unix(m.date, 0)) || msg.Read != m.read || msg.Flagged != m.flagged || msg.MessageIDHeader != "parity.1@x.example" {
				t.Fatalf("%+v", msg)
			}
		})
	}

	t.Run("source/partial and cut", func(t *testing.T) {
		writeEmlx(t, home, "ACC-1", []string{"INBOX"}, 1006, plain, true)
		src, err := brEng.Source(ctx, 1006)
		if err != nil || !src.Partial || !bytes.Equal(src.Data, plain) {
			t.Fatalf("partial: %+v %v", src.Partial, err)
		}
		long := append([]byte("From: a@x.example\r\nContent-Type: text/plain\r\n\r\n"), bytes.Repeat([]byte("x"), brokerMaxSource)...)
		writeEmlx(t, home, "ACC-1", []string{"INBOX"}, 1004, long, false)
		src, err = brEng.Source(ctx, 1004)
		if err != nil || !src.Truncated || len(src.Data) != brokerMaxSource || src.Size != int64(len(long)) || !bytes.Equal(src.Data, long[:brokerMaxSource]) {
			t.Fatalf("cut: truncated=%v len=%d size=%d %v", src.Truncated, len(src.Data), src.Size, err)
		}
		// The text is cut, so this tool does not pretend to have it.
		if _, err := brEng.Message(ctx, "1004", true); !errors.Is(err, ErrSourceUnsupported) {
			t.Fatalf("a cut text must be unsupported: %v", err)
		}
	})

	t.Run("source/not here", func(t *testing.T) {
		// 1012: its mailbox folder is there, its file is not. 3021: a local
		// mailbox with no account in its URL. 3045: a URL that ends in a slash.
		for _, id := range []int64{1012, 3021, 3045} {
			if _, err := brEng.Source(ctx, id); !errors.Is(err, ErrSourceNotHere) {
				t.Fatalf("%d: want ErrSourceNotHere, got %v", id, err)
			}
			if _, err := brEng.Message(ctx, strconv.FormatInt(id, 10), true); !errors.Is(err, ErrSourceNotHere) || !brokerMayFallBack(err) {
				t.Fatalf("%d: message: %v", id, err)
			}
		}
		// A link in place of the message file is never followed.
		target := writeEmlx(t, home, "ACC-1", []string{"INBOX"}, 1008, plain, false)
		link := filepath.Join(filepath.Dir(target), "1010.emlx")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := brEng.Source(ctx, 1010); !errors.Is(err, ErrSourceNotHere) || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("a link: %v", err)
		}
		os.Remove(link)
	})

	t.Run("source/refused", func(t *testing.T) {
		// 3030 is deleted in the index (its file is there all the same), and
		// 424242 is in no index: both stand.
		writeEmlx(t, home, "ACC-1", []string{"INBOX"}, 3030, plain, false)
		for _, id := range []int64{3030, 424242} {
			_, err := brEng.Source(ctx, id)
			var r ErrBrokerRefused
			if !errors.As(err, &r) || r.Code != "bad_request" || brokerMayFallBack(err) {
				t.Fatalf("%d: %v", id, err)
			}
		}
		// 3022 is in a mailbox of an account Mail no longer has: the broker
		// gives the bytes, and naming the mailbox fails as Ref fails.
		writeEmlx(t, home, "GONE", []string{"INBOX"}, 3022, plain, false)
		if src, err := brEng.Source(ctx, 3022); err != nil || src.MailboxURL != "imap://GONE/INBOX" {
			t.Fatalf("%+v %v", src.MailboxURL, err)
		}
		_, msgErr := brEng.Message(ctx, "3022", true)
		_, refErr := brEng.Ref(ctx, "3022")
		if msgErr == nil || refErr == nil || msgErr.Error() != refErr.Error() || brokerMayFallBack(msgErr) {
			t.Fatalf("message %v, ref %v", msgErr, refErr)
		}
	})
}

// --- the broker that was installed before 0.2.0 ----------------------------

// oldServerEnv names the test_server example of XCOM Broker 0.1.0 (the xcom
// repo at 79d988a). That broker knows neither mail.source nor a search with
// no text filter, and this tool must go on working with it: it may be
// installed for a while after this tool is.
const oldServerEnv = "XCOM_BROKER_OLD_TEST_SERVER"

func TestBrokerBeforeSourceStillWorks(t *testing.T) {
	bin := os.Getenv(oldServerEnv)
	if bin == "" {
		t.Skipf("set %s to the 0.1.0 test_server to run this", oldServerEnv)
	}
	fx := buildParityFixture()
	srv := startParityServer(t, bin, fx, true)
	ctx := context.Background()
	goEng := NewIndexEngine(srv.index, parityAccounts)
	brEng := NewBrokerEngine(srv.socket, BrokerChannelCLI, parityAccounts)

	// What it always did, it still does.
	q := SearchQuery{SubjectContains: "invoice"}
	goRes, goErr := goEng.Search(ctx, q)
	brRes, brErr := brEng.Search(ctx, q)
	if goErr != nil || brErr != nil || len(brRes.Messages) == 0 || diffResults(goRes, brRes) != "" {
		t.Fatalf("a text search: index %v, broker %v\n%s", goErr, brErr, diffResults(goRes, brRes))
	}

	// mail.source: "unknown verb". Mail's scripting may read the email, and
	// the broker is not asked again.
	writeEmlx(t, parityHome(srv), "ACC-1", []string{"INBOX"}, 1002, []byte("Subject: x\r\n\r\ny"), false)
	for i := 0; i < 2; i++ {
		_, err := brEng.Source(ctx, 1002)
		if !errors.Is(err, ErrBrokerNoSource) || !brokerMayFallBack(err) {
			t.Fatalf("call %d: want ErrBrokerNoSource, got %v", i, err)
		}
	}
	if !brEng.noSource.Load() {
		t.Fatal("the answer was not remembered")
	}

	// A search with no text filter: the old broker's own refusal counts as
	// "cannot", the outcome this tool had before, and is remembered.
	day := func(off int64) *time.Time { d := time.Unix(parityBase-off, 0).UTC(); return &d }
	flags := SearchQuery{UnreadOnly: true, DateFrom: day(7 * 86400), DateTo: day(0)}
	for i := 0; i < 2; i++ {
		_, err := brEng.Search(ctx, flags)
		var c ErrBrokerCannot
		if !errors.As(err, &c) || !brokerMayFallBack(err) {
			t.Fatalf("call %d: want ErrBrokerCannot, got %v", i, err)
		}
	}
	if !brEng.noTextless.Load() {
		t.Fatal("the answer was not remembered")
	}
	// And a text search still goes through afterwards.
	if _, err := brEng.Search(ctx, q); err != nil {
		t.Fatal(err)
	}
}
