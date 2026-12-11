package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
	"github.com/maximbilan/apple-mail-mcp-go/skill"
)

// cliMail is what the CLI needs from the mail client; tests replace it.
type cliMail interface {
	ListMailboxes(ctx context.Context, account string) ([]mail.Mailbox, error)
	SearchMessages(ctx context.Context, q mail.SearchQuery) (mail.SearchResult, error)
	GetMessageUncut(ctx context.Context, messageID string, includeBody bool) (mail.Message, error)
	GetMessageUncutViaMail(ctx context.Context, messageID string, includeBody bool) (mail.Message, error)
	Thread(ctx context.Context, id string) (mail.SearchResult, error)
	Ref(ctx context.Context, id string) (string, error)
	AttachmentFullText(ctx context.Context, messageID string, number int) (mail.AttachmentText, error)
	AttachmentBytes(ctx context.Context, messageID string, number int) (string, string, []byte, error)
	SaveAttachmentTo(ctx context.Context, messageID string, number int, dir string) (mail.SavedAttachment, error)
	CreateDraft(ctx context.Context, input mail.ComposeInput) (mail.DraftResult, error)
	ReplyDraft(ctx context.Context, input mail.ReplyInput) (mail.ReplyResult, error)
	MoveMessage(ctx context.Context, messageID, targetMailbox string) error
	GetUnreadCount(ctx context.Context, account string) (mail.UnreadCounts, error)
	HasIndex() bool
}

type cli struct {
	mail      cliMail
	accounts  func(context.Context) ([]mail.AccountInfo, error)
	doctor    func(context.Context) doctorReport
	out       io.Writer
	errOut    io.Writer
	in        io.Reader
	outIsTTY  bool
	json      bool
	name      string
	downloads string
	// saveFolders lists where attachments may be saved, read afresh.
	saveFolders func() mail.SaveFolderReport
	now         func() time.Time
	// batch proposes and runs clean-up batches; nil where there are none.
	batch *mail.Batcher
}

type command struct {
	name    string
	args    string
	summary string
	run     func(c *cli, ctx context.Context, args []string) error
}

var commands []command

func init() {
	commands = []command{
		{"accounts", "", "Accounts with their addresses", (*cli).cmdAccounts},
		{"folders", "[account]", "Folders with unread counts", (*cli).cmdFolders},
		{"emails", "[scope] [--filter F] [--page N]", "Newest emails in every inbox, or in one scope", (*cli).cmdEmails},
		{"search", "[words] [--filter F] [--in scope] [--page N]", "Search every folder of every account", (*cli).cmdSearch},
		{"senders", "--in <Account|Account:Folder> [--filter F] [--max-rows N]", "Count the emails per sender in one account (read only)", (*cli).cmdSenders},
		{"read", "<id>", "One email: headers, link, attachments and the whole text", (*cli).cmdRead},
		{"thread", "<id>", "Every email of the conversation, oldest first", (*cli).cmdThread},
		{"attachment", "<id> [n] [--text | --save [--dir D] | --stream]", "List attachments, read one as text, save it or stream it", (*cli).cmdAttachment},
		{"save-folders", "", "Folders an attachment can be saved in", (*cli).cmdSaveFolders},
		{"unread", "[account]", "Unread counts per folder", (*cli).cmdUnread},
		{"draft", "--to A --subject S --body B | --reply-to <id> --body B", "Save an email unsent in Drafts (nothing is ever sent)", (*cli).cmdDraft},
		{"move", "<id> <folder>", "Move one email to a folder of its account", (*cli).cmdMove},
		{"batch", "propose|run|log ...", "Clean up one inbox: trash, file or mark many emails after the owner confirms in a window", (*cli).cmdBatch},
		{"doctor", "", "Check permissions and speed, and say what to fix", (*cli).cmdDoctor},
		{"health", "[--fix | --auto | --install | --uninstall]", "Check the assistant's AI connection, repair it, say why it fails", (*cli).cmdHealth},
		{"skill", "", "Print the agent guide (SKILL.md)", (*cli).cmdSkill},
	}
	// email is Spark's alias for thread's single-message form.
	commands = append(commands, command{"email", "<id>", "Same as read", (*cli).cmdRead})
}

func findCommand(name string) *command {
	for i := range commands {
		if commands[i].name == name {
			return &commands[i]
		}
	}
	return nil
}

func isCLICommand(name string) bool {
	return findCommand(name) != nil || name == "help" || name == "version"
}

// run executes one CLI call and returns the exit code: 0 done, 1 failed,
// 2 used wrongly.
func (c *cli) run(ctx context.Context, args []string) int {
	var rest []string
	for _, a := range args {
		if a == "--json" {
			c.json = true
			continue
		}
		rest = append(rest, a)
	}
	if len(rest) == 0 || rest[0] == "help" || rest[0] == "-h" || rest[0] == "--help" {
		if len(rest) > 1 {
			if cmd := findCommand(rest[1]); cmd != nil {
				c.commandHelp(cmd)
				return 0
			}
		}
		c.help()
		return 0
	}
	if rest[0] == "version" || rest[0] == "--version" {
		return c.finish(c.emit(map[string]string{"version": version}, func(w io.Writer) { fmt.Fprintln(w, version) }))
	}
	cmd := findCommand(rest[0])
	if cmd == nil {
		c.failText(fmt.Sprintf("unknown command %q. Run `%s help`.", rest[0], c.name))
		return 2
	}
	for _, a := range rest[1:] {
		if a == "-h" || a == "--help" {
			c.commandHelp(cmd)
			return 0
		}
	}
	return c.finish(cmd.run(c, ctx, rest[1:]))
}

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func (c *cli) finish(err error) int {
	if err == nil {
		return 0
	}
	if errors.As(err, new(silentFail)) {
		return 1
	}
	c.failText(friendly(err.Error(), c.name))
	var u usageError
	if errors.As(err, &u) {
		return 2
	}
	return 1
}

func (c *cli) failText(msg string) {
	if c.json {
		var buf bytes.Buffer
		_ = json.NewEncoder(&buf).Encode(map[string]any{"error": map[string]string{"message": msg}})
		_, _ = c.out.Write(jsonSafe(buf.Bytes()))
		return
	}
	fmt.Fprintln(c.errOut, terminalSafe("Error: "+msg))
}

// emit prints v as JSON with --json, otherwise calls text.
func (c *cli) emit(v any, text func(io.Writer)) error {
	if c.json {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		if err := enc.Encode(v); err != nil {
			return err
		}
		_, err := c.out.Write(jsonSafe(buf.Bytes()))
		return err
	}
	// Text output carries subjects, names and bodies from email. It goes
	// through one filter, whatever engine found it.
	var buf strings.Builder
	text(&buf)
	_, err := io.WriteString(c.out, terminalSafe(buf.String()))
	return err
}

func (c *cli) help() {
	w := c.out
	fmt.Fprintf(w, "%s %s: Apple Mail from the command line. It reads, searches, saves and drafts. It can never send.\n\n", c.name, version)
	fmt.Fprintf(w, "Usage: %s <command> [options]   (add --json to any command)\n\n", c.name)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, cmd := range commands {
		if cmd.name == "email" {
			continue
		}
		fmt.Fprintf(tw, "  %s %s\t%s\n", cmd.name, cmd.args, cmd.summary)
	}
	fmt.Fprintf(tw, "  mcp [--read-only|--write-only]\tServe the same mail tools to an AI app over MCP (stdio)\n")
	fmt.Fprintf(tw, "  version\tPrint the version\n")
	tw.Flush()
	fmt.Fprintf(w, "\nFilters (Gmail style, combine freely):\n%s\n", indent(mail.FilterHelp, "  "))
	fmt.Fprintf(w, "\nScopes: an account name, one of its addresses, Account:Folder, or a folder name in every account.\n")
	fmt.Fprintf(w, "Ids: the number in the ID column, or the full mref: reference.\n")
	fmt.Fprintf(w, "Help on one command: %s help <command>\n", c.name)
}

func (c *cli) commandHelp(cmd *command) {
	fmt.Fprintf(c.out, "%s %s %s\n  %s\n", c.name, cmd.name, cmd.args, cmd.summary)
	if cmd.name == "batch" {
		fmt.Fprintln(c.out, batchHelp)
	}
	if cmd.name == "senders" {
		fmt.Fprintln(c.out, sendersHelp)
	}
	if fs := cmd.flags(); fs != nil {
		fmt.Fprintln(c.out, "Options:")
		fs.SetOutput(c.out)
		fs.PrintDefaults()
	}
}

func indent(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = prefix + lines[i]
	}
	return strings.Join(lines, "\n")
}

// listFlag collects a repeatable flag; commas also separate values.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error {
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			*l = append(*l, p)
		}
	}
	return nil
}

// parseArgs lets flags and positional arguments mix, as most CLIs do; Go's
// flag package alone stops at the first positional one.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			continue
		}
		flags = append(flags, a)
		name := strings.TrimLeft(a, "-")
		if strings.Contains(name, "=") {
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			return nil, usageError{fmt.Sprintf("unknown option %s", a)}
		}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			continue
		}
		if i+1 >= len(args) {
			return nil, usageError{fmt.Sprintf("option %s needs a value", a)}
		}
		i++
		flags = append(flags, args[i])
	}
	if err := fs.Parse(flags); err != nil {
		return nil, usageError{err.Error()}
	}
	return pos, nil
}

// flags returns the option set of a command, for help.
func (cmd *command) flags() *flag.FlagSet {
	fs := flag.NewFlagSet(cmd.name, flag.ContinueOnError)
	switch cmd.name {
	case "emails", "search":
		registerSearchFlags(fs, &searchFlags{})
	case "attachment":
		registerAttachmentFlags(fs, &attachmentFlags{})
	case "draft":
		registerDraftFlags(fs, &draftFlags{})
	case "batch":
		registerBatchFlags(fs, &batchFlags{})
	case "senders":
		registerSendersFlags(fs, &sendersFlags{})
	default:
		return nil
	}
	return fs
}

// ---- accounts and folders

func (c *cli) cmdAccounts(ctx context.Context, args []string) error {
	if len(args) > 0 {
		return usageError{"accounts takes no arguments"}
	}
	accounts, err := c.accounts(ctx)
	if err != nil {
		return err
	}
	return c.emit(map[string]any{"accounts": accounts}, func(w io.Writer) {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "Account\tAddresses\tOn")
		for _, a := range accounts {
			on := "yes"
			if !a.Enabled {
				on = "no"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\n", oneLine(a.Name), oneLine(strings.Join(a.Addresses, ", ")), on)
		}
		tw.Flush()
		fmt.Fprintf(w, "Folders on this Mac only are under the account %q.\n", mail.LocalAccount)
	})
}

type folderRow struct {
	Account string `json:"account"`
	Folder  string `json:"folder"`
	Scope   string `json:"scope"`
	Unread  int    `json:"unread"`
}

func (c *cli) cmdFolders(ctx context.Context, args []string) error {
	if len(args) > 1 {
		return usageError{"folders takes at most one account"}
	}
	accounts, err := c.accounts(ctx)
	if err != nil {
		return err
	}
	var names []string
	if len(args) == 1 {
		name, folder := mail.ResolveScope(args[0], accounts)
		if name == "" || folder != "" {
			return fmt.Errorf("%q is not an account. Run `%s accounts`", args[0], c.name)
		}
		names = []string{name}
	} else {
		for _, a := range accounts {
			if a.Enabled {
				names = append(names, a.Name)
			}
		}
	}
	var rows []folderRow
	for _, name := range names {
		boxes, err := c.mail.ListMailboxes(ctx, name)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for _, b := range boxes {
			rows = append(rows, folderRow{Account: name, Folder: b.Name, Scope: name + ":" + b.Name, Unread: b.UnreadCount})
		}
	}
	return c.emit(map[string]any{"folders": rows}, func(w io.Writer) {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "Scope\tUnread")
		for _, r := range rows {
			fmt.Fprintf(tw, "%s\t%d\n", oneLine(r.Scope), r.Unread)
		}
		tw.Flush()
	})
}

// ---- emails and search

type searchFlags struct {
	filter   string
	in       string
	page     int
	pageSize int
	order    string
}

func registerSearchFlags(fs *flag.FlagSet, f *searchFlags) {
	fs.StringVar(&f.filter, "filter", "", "Gmail-style filter, for example \"from:alice newer_than:7d has:attachment\"")
	fs.StringVar(&f.in, "in", "", "Scope: account, address, Account:Folder or a folder name")
	fs.IntVar(&f.page, "page", 1, "Page number, from 1")
	fs.IntVar(&f.pageSize, "page-size", 50, "Emails per page, at most 200")
	fs.StringVar(&f.order, "order", "descending", "descending (newest first) or ascending")
}

type emailRow struct {
	ID            string `json:"id"`
	Ref           string `json:"ref"`
	Date          string `json:"date"`
	From          string `json:"from"`
	Subject       string `json:"subject"`
	Account       string `json:"account"`
	Folder        string `json:"folder"`
	Unread        bool   `json:"unread"`
	Flagged       bool   `json:"flagged"`
	HasAttachment bool   `json:"has_attachment"`
}

type emailList struct {
	Emails   []emailRow `json:"emails"`
	Page     int        `json:"page"`
	PageSize int        `json:"page_size"`
	More     bool       `json:"more"`
	Engine   string     `json:"engine"`
	Note     string     `json:"note,omitempty"`
}

func (c *cli) cmdEmails(ctx context.Context, args []string) error {
	return c.list(ctx, args, true)
}

func (c *cli) cmdSearch(ctx context.Context, args []string) error {
	return c.list(ctx, args, false)
}

// list serves emails (every inbox unless a scope is given) and search (every
// folder; positional words are matched like bare filter words).
func newSearchFlagSet(f *searchFlags) *flag.FlagSet {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	registerSearchFlags(fs, f)
	return fs
}

func (c *cli) list(ctx context.Context, args []string, inboxes bool) error {
	var f searchFlags
	pos, err := parseArgs(newSearchFlagSet(&f), args)
	if err != nil {
		return err
	}
	if f.page < 1 || f.pageSize < 1 || f.pageSize > 200 {
		return usageError{"--page must be 1 or more and --page-size 1 to 200"}
	}
	q := mail.SearchQuery{Limit: f.pageSize, Offset: (f.page - 1) * f.pageSize}
	switch f.order {
	case "descending", "desc":
	case "ascending", "asc":
		q.Ascending = true
	default:
		return usageError{"--order must be ascending or descending"}
	}
	scope := f.in
	if inboxes {
		if len(pos) > 1 {
			return usageError{"emails takes one scope; use search to look for words"}
		}
		if len(pos) == 1 {
			if scope != "" {
				return usageError{"give the scope once"}
			}
			scope = pos[0]
		}
	} else {
		filter := f.filter
		if len(pos) > 0 {
			filter = strings.TrimSpace(quoteWords(pos) + " " + filter)
		}
		f.filter = filter
	}
	if err := mail.ParseFilter(f.filter, &q, c.now()); err != nil {
		return usageError{err.Error()}
	}
	if scope != "" {
		accounts, err := c.accounts(ctx)
		if err != nil {
			return err
		}
		q.Account, q.Mailbox = mail.ResolveScope(scope, accounts)
		q.MailboxExact = q.Mailbox != ""
	} else if inboxes {
		q.Mailbox, q.MailboxExact = "INBOX", true
	}
	res, err := c.mail.SearchMessages(ctx, q)
	if err != nil {
		return err
	}
	out := emailList{Page: f.page, PageSize: f.pageSize, More: res.More, Engine: res.Engine, Emails: []emailRow{}}
	for _, m := range res.Messages {
		out.Emails = append(out.Emails, c.row(m))
	}
	out.Note = listNote(res, inboxes || scope != "")
	return c.emit(out, func(w io.Writer) {
		if len(out.Emails) == 0 {
			fmt.Fprintln(w, "No emails found.")
		} else {
			tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tDate\tFrom\tSubject\tFolder\tFlags")
			for _, r := range out.Emails {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, localTime(r.Date), clip(oneLine(r.From), 36), clip(oneLine(r.Subject), 64), oneLine(r.Account+":"+r.Folder), flagWords(r))
			}
			tw.Flush()
		}
		if out.More {
			fmt.Fprintf(w, "More results: --page %d\n", f.page+1)
		}
		if out.Note != "" {
			fmt.Fprintln(w, "Note: "+out.Note)
		}
	})
}

// quoteWords keeps each positional argument one search word or phrase.
func quoteWords(words []string) string {
	var parts []string
	for _, w := range words {
		if strings.ContainsAny(w, " \t") {
			w = `"` + strings.ReplaceAll(w, `"`, "") + `"`
		}
		parts = append(parts, w)
	}
	return strings.Join(parts, " ")
}

func listNote(res mail.SearchResult, scoped bool) string {
	var notes []string
	if res.Engine == "mail" {
		if scoped {
			notes = append(notes, "slow engine (the fast mail index is not available); run `apple-mail doctor`.")
		} else {
			notes = append(notes, "slow engine: only inboxes were searched, so filed and older mail may be missing; \"not found\" is not proof. Run `apple-mail doctor`.")
		}
	}
	if res.Truncated {
		notes = append(notes, fmt.Sprintf("only the newest %d of %d messages were looked at.", res.Scanned, res.MailboxSize))
	}
	return strings.Join(notes, " ")
}

func (c *cli) row(m mail.MessageSummary) emailRow {
	id := m.ID
	if c.mail.HasIndex() {
		id = numericID(m.ID)
	}
	return emailRow{
		ID: id, Ref: m.ID, Date: isoTime(m.Date), From: m.Sender, Subject: m.Subject,
		Account: m.Account, Folder: m.Mailbox, Unread: !m.Read, Flagged: m.Flagged, HasAttachment: m.HasAttachment,
	}
}

func numericID(ref string) string {
	if i := strings.LastIndex(ref, ":"); i >= 0 && strings.HasPrefix(ref, "mref:") {
		return ref[i+1:]
	}
	return ref
}

func flagWords(r emailRow) string {
	var f []string
	if r.Unread {
		f = append(f, "unread")
	}
	if r.Flagged {
		f = append(f, "flagged")
	}
	if r.HasAttachment {
		f = append(f, "attachment")
	}
	return strings.Join(f, ",")
}

// ---- read and thread

type attachmentRow struct {
	Number int    `json:"number"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Size   int64  `json:"size"`
}

type emailView struct {
	ID          string          `json:"id"`
	Ref         string          `json:"ref"`
	Link        string          `json:"link,omitempty"`
	Account     string          `json:"account,omitempty"`
	Folder      string          `json:"folder"`
	From        string          `json:"from"`
	To          []string        `json:"to"`
	Cc          []string        `json:"cc"`
	Date        string          `json:"date"`
	Subject     string          `json:"subject"`
	Unread      bool            `json:"unread"`
	Flagged     bool            `json:"flagged"`
	Attachments []attachmentRow `json:"attachments"`
	// AttachmentsIncomplete is set when the email was read from its stored
	// source and its list of attachments may be missing some.
	AttachmentsIncomplete bool   `json:"attachments_incomplete,omitempty"`
	Body                  string `json:"body"`
}

func (c *cli) oneID(args []string, what string) (string, error) {
	if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
		return "", usageError{what + " needs one email id"}
	}
	return args[0], nil
}

func (c *cli) cmdRead(ctx context.Context, args []string) error {
	id, err := c.oneID(args, "read")
	if err != nil {
		return err
	}
	view, err := c.view(ctx, id, "")
	if err != nil {
		return err
	}
	return c.emit(map[string]any{"email": view}, func(w io.Writer) { printView(w, view) })
}

func (c *cli) view(ctx context.Context, id, account string) (emailView, error) {
	ref, err := c.mail.Ref(ctx, id)
	if err != nil {
		return emailView{}, err
	}
	msg, err := c.mail.GetMessageUncut(ctx, ref, true)
	if err != nil {
		return emailView{}, err
	}
	if account == "" && strings.HasPrefix(ref, "mref:") {
		account = refAccount(ref)
	}
	v := emailView{
		ID: numericID(ref), Ref: ref, Link: mail.MessageLink(msg.MessageIDHeader), Account: account, Folder: msg.Mailbox,
		From: msg.Sender, To: nonNil(msg.Recipients), Cc: nonNil(msg.CC), Date: isoTime(msg.Date), Subject: msg.Subject,
		Unread: !msg.Read, Flagged: msg.Flagged, Body: msg.Body, Attachments: []attachmentRow{},
		AttachmentsIncomplete: msg.AttachmentsIncomplete,
	}
	for _, a := range msg.Attachments {
		v.Attachments = append(v.Attachments, attachmentRow{Number: a.Number, Name: a.Name, Type: a.Type, Size: a.Size})
	}
	return v, nil
}

func refAccount(ref string) string {
	parts := strings.SplitN(strings.TrimPrefix(ref, "mref:"), ":", 3)
	if len(parts) != 3 {
		return ""
	}
	if a, err := url.QueryUnescape(parts[0]); err == nil {
		return a
	}
	return parts[0]
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func printView(w io.Writer, v emailView) {
	fmt.Fprintf(w, "ID: %s\n", v.ID)
	if v.Link != "" {
		fmt.Fprintf(w, "Link: %s\n", oneLine(v.Link))
	}
	fmt.Fprintf(w, "Folder: %s\n", oneLine(strings.TrimPrefix(v.Account+":"+v.Folder, ":")))
	fmt.Fprintf(w, "Date: %s\n", localTime(v.Date))
	fmt.Fprintf(w, "From: %s\n", oneLine(v.From))
	if len(v.To) > 0 {
		fmt.Fprintf(w, "To: %s\n", oneLine(strings.Join(v.To, ", ")))
	}
	if len(v.Cc) > 0 {
		fmt.Fprintf(w, "Cc: %s\n", oneLine(strings.Join(v.Cc, ", ")))
	}
	fmt.Fprintf(w, "Subject: %s\n", oneLine(v.Subject))
	var flags []string
	if v.Unread {
		flags = append(flags, "unread")
	}
	if v.Flagged {
		flags = append(flags, "flagged")
	}
	if len(flags) > 0 {
		fmt.Fprintf(w, "Flags: %s\n", strings.Join(flags, ", "))
	}
	if len(v.Attachments) > 0 {
		fmt.Fprintln(w, "Attachments:")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "  #\tName\tType\tSize")
		for _, a := range v.Attachments {
			number := strconv.Itoa(a.Number)
			if a.Number == 0 {
				number = "-" // named only: Mail was not asked, so it has no number here
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", number, oneLine(a.Name), oneLine(a.Type), humanSize(a.Size))
		}
		tw.Flush()
	}
	if v.AttachmentsIncomplete {
		fmt.Fprintln(w, oneLine("Mail could not be asked for its attachment list, so attachments are named only and some may be missing. Where Mail can be reached run: apple-mail attachment "+v.ID))
	}
	fmt.Fprintf(w, "\n%s\n", strings.TrimRight(v.Body, "\n"))
}

func (c *cli) cmdThread(ctx context.Context, args []string) error {
	id, err := c.oneID(args, "thread")
	if err != nil {
		return err
	}
	note := ""
	var views []emailView
	res, err := c.mail.Thread(ctx, id)
	switch {
	case errors.Is(err, mail.ErrNeedsIndex), errors.Is(err, mail.ErrNoThreads):
		note = "showing this one email only: " + strings.TrimPrefix(err.Error(), "needs_index: ")
		v, err := c.view(ctx, id, "")
		if err != nil {
			return err
		}
		views = append(views, v)
	case err != nil:
		return err
	default:
		for _, m := range res.Messages {
			v, err := c.view(ctx, m.ID, m.Account)
			if err != nil {
				return fmt.Errorf("email %s of the thread: %w", numericID(m.ID), err)
			}
			views = append(views, v)
		}
	}
	return c.emit(map[string]any{"thread": map[string]any{"count": len(views), "emails": views}, "note": note}, func(w io.Writer) {
		fmt.Fprintf(w, "Thread: %d emails\n", len(views))
		if note != "" {
			fmt.Fprintln(w, "Note: "+note)
		}
		for i, v := range views {
			fmt.Fprintf(w, "\n== %d/%d ==\n", i+1, len(views))
			printView(w, v)
		}
	})
}

// ---- attachments

type attachmentFlags struct {
	text   bool
	save   bool
	dir    string
	stream bool
}

func registerAttachmentFlags(fs *flag.FlagSet, f *attachmentFlags) {
	fs.BoolVar(&f.text, "text", false, "Print the attachment's text (PDF, Word, RTF, ODT, HTML, text, CSV, calendar, contact, attached email)")
	fs.BoolVar(&f.save, "save", false, "Save the file, never replacing one, marked as downloaded (default folder: Downloads)")
	fs.StringVar(&f.dir, "dir", "", "Folder for --save: one of the save folders, or a folder inside one (see: save-folders)")
	fs.BoolVar(&f.stream, "stream", false, "Write the raw file to stdout (redirect it to a file)")
}

func (c *cli) cmdAttachment(ctx context.Context, args []string) error {
	var f attachmentFlags
	fs := flag.NewFlagSet("attachment", flag.ContinueOnError)
	registerAttachmentFlags(fs, &f)
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	modes := 0
	for _, on := range []bool{f.text, f.save, f.stream} {
		if on {
			modes++
		}
	}
	if modes > 1 {
		return usageError{"choose one of --text, --save and --stream"}
	}
	if f.dir != "" && !f.save {
		return usageError{"--dir goes with --save"}
	}
	if len(pos) < 1 || len(pos) > 2 {
		return usageError{"attachment needs an email id and, to pick one, its number"}
	}
	ref, err := c.mail.Ref(ctx, pos[0])
	if err != nil {
		return err
	}
	if len(pos) == 1 {
		if modes > 0 {
			return usageError{"say which attachment: attachment <id> <n> with --text, --save or --stream"}
		}
		msg, err := c.mail.GetMessageUncutViaMail(ctx, ref, false)
		if err != nil {
			return err
		}
		rows := []attachmentRow{}
		for _, a := range msg.Attachments {
			rows = append(rows, attachmentRow{Number: a.Number, Name: a.Name, Type: a.Type, Size: a.Size})
		}
		return c.emit(map[string]any{"attachments": rows}, func(w io.Writer) {
			if len(rows) == 0 {
				fmt.Fprintln(w, "This email has no attachments.")
				return
			}
			tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "#\tName\tType\tSize")
			for _, a := range rows {
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", a.Number, oneLine(a.Name), oneLine(a.Type), humanSize(a.Size))
			}
			tw.Flush()
		})
	}
	n, err := strconv.Atoi(pos[1])
	if err != nil || n < 1 {
		return usageError{"the attachment number must be 1 or more"}
	}
	switch {
	case f.text:
		t, err := c.mail.AttachmentFullText(ctx, ref, n)
		if err != nil {
			return err
		}
		out := map[string]any{"number": n, "name": t.Name, "type": t.Type, "kind": t.Kind, "pages": t.Pages, "characters": t.TotalChars, "text": t.Text, "unreadable": t.Unreadable}
		return c.emit(map[string]any{"attachment": out}, func(w io.Writer) {
			if t.Unreadable != "" {
				fmt.Fprintf(w, "No text: %s. %s\n", oneLine(t.Unreadable), unreadableHint(t.Unreadable))
				return
			}
			fmt.Fprintln(w, t.Text)
		})
	case f.save:
		dir := f.dir
		if dir == "" {
			dir = c.downloads
		}
		saved, err := c.mail.SaveAttachmentTo(ctx, ref, n, dir)
		if err != nil {
			return err
		}
		return c.emit(map[string]any{"saved": map[string]any{"path": saved.Path, "name": saved.Name, "type": saved.Type, "size": saved.Size}}, func(w io.Writer) {
			fmt.Fprintf(w, "Saved: %s (%s)\n", oneLine(saved.Path), humanSize(int64(saved.Size)))
		})
	case f.stream:
		if c.outIsTTY {
			return usageError{"--stream writes raw bytes: redirect it, for example > file.pdf"}
		}
		if c.json {
			return usageError{"--stream cannot be combined with --json"}
		}
		_, _, data, err := c.mail.AttachmentBytes(ctx, ref, n)
		if err != nil {
			return err
		}
		_, err = c.out.Write(data)
		return err
	}
	msg, err := c.mail.GetMessageUncutViaMail(ctx, ref, false)
	if err != nil {
		return err
	}
	for _, a := range msg.Attachments {
		if a.Number == n {
			row := attachmentRow{Number: a.Number, Name: a.Name, Type: a.Type, Size: a.Size}
			return c.emit(map[string]any{"attachment": row}, func(w io.Writer) {
				fmt.Fprintf(w, "Number: %d\nName: %s\nType: %s\nSize: %s\nEmail: %s\n", a.Number, oneLine(a.Name), oneLine(a.Type), humanSize(a.Size), oneLine(numericID(ref)))
				fmt.Fprintln(w, "Read it with --text, save it with --save, or stream it with --stream.")
			})
		}
	}
	return fmt.Errorf("this email has no attachment %d (it has %d)", n, len(msg.Attachments))
}

func unreadableHint(kind string) string {
	switch kind {
	case "scan":
		return "This PDF is a scan with no text layer; save it and open it."
	case "locked":
		return "This PDF needs a password."
	case "picture":
		return "Pictures have no text; save it to look at it."
	case "damaged":
		return "The file could not be read; open it in Apple Mail."
	case "empty":
		return "The file has no text."
	}
	return "This type of file cannot be read as text; save it instead."
}

// ---- unread

func (c *cli) cmdUnread(ctx context.Context, args []string) error {
	if len(args) > 1 {
		return usageError{"unread takes at most one account"}
	}
	account := ""
	if len(args) == 1 {
		accounts, err := c.accounts(ctx)
		if err != nil {
			return err
		}
		name, folder := mail.ResolveScope(args[0], accounts)
		if name == "" || folder != "" {
			return fmt.Errorf("%q is not an account. Run `%s accounts`", args[0], c.name)
		}
		account = name
	}
	counts, err := c.mail.GetUnreadCount(ctx, account)
	if err != nil {
		return err
	}
	var rows []folderRow
	for _, m := range counts.Mailboxes {
		if m.Unread > 0 {
			rows = append(rows, folderRow{Account: m.Account, Folder: m.Mailbox, Scope: m.Account + ":" + m.Mailbox, Unread: m.Unread})
		}
	}
	return c.emit(map[string]any{"total": counts.Total, "folders": nonNilRows(rows)}, func(w io.Writer) {
		fmt.Fprintf(w, "Unread: %d\n", counts.Total)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for _, r := range rows {
			fmt.Fprintf(tw, "  %s\t%d\n", oneLine(r.Scope), r.Unread)
		}
		tw.Flush()
	})
}

func nonNilRows(r []folderRow) []folderRow {
	if r == nil {
		return []folderRow{}
	}
	return r
}

// ---- draft and move

type draftFlags struct {
	to, cc   listFlag
	subject  string
	body     string
	bodyFile string
	account  string
	replyTo  string
	attach   pathFlag
}

// pathFlag collects a repeatable flag whose values are taken whole: a file
// name may hold a comma, so nothing is split.
type pathFlag []string

func (p *pathFlag) String() string { return strings.Join(*p, " ") }
func (p *pathFlag) Set(v string) error {
	*p = append(*p, v)
	return nil
}

func registerDraftFlags(fs *flag.FlagSet, f *draftFlags) {
	fs.Var(&f.to, "to", "Recipient; repeat or separate with commas. Only people already written to")
	fs.Var(&f.cc, "cc", "Cc recipient; same rule as --to")
	fs.StringVar(&f.subject, "subject", "", "Subject")
	fs.StringVar(&f.body, "body", "", "Plain text body")
	fs.StringVar(&f.bodyFile, "body-file", "", "Read the body from this file, or - for stdin")
	fs.StringVar(&f.account, "account", "", "Account to write from (name or address)")
	fs.StringVar(&f.replyTo, "reply-to", "", "Email id to answer: the reply goes to its sender, in its thread, with the original quoted")
	fs.Var(&f.attach, "attach", "Full path of a file to attach; repeat for more (at most 10, 25 MB in all). The file must be in Downloads or in a folder the owner of this Mac chose: see save-folders")
}

// printAttached writes one line per file Mail holds on the draft.
func printAttached(w io.Writer, files []mail.DraftFile) {
	files = mail.CleanDraftFiles(files)
	for _, a := range files {
		fmt.Fprintf(w, "Attached: %s (%s)\n", oneLine(a.Name), mail.HumanSize(a.Size))
	}
}

func (c *cli) cmdDraft(ctx context.Context, args []string) error {
	var f draftFlags
	fs := flag.NewFlagSet("draft", flag.ContinueOnError)
	registerDraftFlags(fs, &f)
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageError{"draft takes only options; quote the body: --body \"...\""}
	}
	body := f.body
	if f.bodyFile != "" {
		if body != "" {
			return usageError{"give --body or --body-file, not both"}
		}
		var data []byte
		if f.bodyFile == "-" {
			data, err = io.ReadAll(io.LimitReader(c.in, 1<<20))
		} else {
			data, err = os.ReadFile(f.bodyFile)
		}
		if err != nil {
			return err
		}
		body = string(data)
	}
	if strings.TrimSpace(body) == "" {
		return usageError{"a draft needs a body"}
	}
	if f.replyTo != "" {
		if len(f.to) > 0 || len(f.cc) > 0 || f.subject != "" || f.account != "" {
			return usageError{"a reply goes to the sender in the same thread: drop --to, --cc, --subject and --account"}
		}
		ref, err := c.mail.Ref(ctx, f.replyTo)
		if err != nil {
			return err
		}
		res, err := c.mail.ReplyDraft(ctx, mail.ReplyInput{MessageID: ref, Body: body, Attachments: f.attach})
		if err != nil {
			return err
		}
		out := map[string]any{"status": "saved unsent in Drafts", "to": nonNil(res.Recipients), "sender": res.Sender, "warning": res.Warning, "reply_to": numericID(ref)}
		if len(f.attach) > 0 {
			out["attachments"] = nonNilFiles(res.Attached)
		}
		return c.emit(map[string]any{"draft": out}, func(w io.Writer) {
			fmt.Fprintf(w, "Saved unsent in Drafts, in the thread of email %s.\nTo: %s\n", numericID(ref), oneLine(strings.Join(res.Recipients, ", ")))
			if res.Warning != "" {
				fmt.Fprintln(w, "Warning: "+oneLine(res.Warning))
			}
			fmt.Fprintln(w, "Nothing was sent: open Apple Mail, check it and press Send.")
			printAttached(w, res.Attached)
		})
	}
	if len(f.to) == 0 || strings.TrimSpace(f.subject) == "" {
		return usageError{"a new draft needs --to and --subject (or use --reply-to <id>)"}
	}
	account := f.account
	if account != "" {
		accounts, err := c.accounts(ctx)
		if err != nil {
			return err
		}
		name, folder := mail.ResolveScope(account, accounts)
		if name == "" || folder != "" {
			return fmt.Errorf("%q is not an account. Run `%s accounts`", account, c.name)
		}
		account = name
	}
	res, err := c.mail.CreateDraft(ctx, mail.ComposeInput{To: f.to, CC: f.cc, Subject: f.subject, Body: body, Account: account, Attachments: f.attach})
	if err != nil {
		return err
	}
	out := map[string]any{"status": "saved unsent in Drafts", "id": res.ID, "to": []string(f.to), "cc": nonNil(f.cc), "subject": f.subject}
	if len(f.attach) > 0 {
		out["attachments"] = nonNilFiles(res.Attached)
	}
	return c.emit(map[string]any{"draft": out}, func(w io.Writer) {
		fmt.Fprintf(w, "Saved unsent in Drafts.\nTo: %s\n", strings.Join(f.to, ", "))
		if len(f.cc) > 0 {
			fmt.Fprintf(w, "Cc: %s\n", strings.Join(f.cc, ", "))
		}
		fmt.Fprintln(w, "Nothing was sent: open Apple Mail, check it and press Send.")
		printAttached(w, res.Attached)
	})
}

func nonNilFiles(f []mail.DraftFile) []mail.DraftFile {
	if f = mail.CleanDraftFiles(f); f == nil {
		return []mail.DraftFile{}
	}
	return f
}

func (c *cli) cmdMove(ctx context.Context, args []string) error {
	if len(args) != 2 {
		return usageError{"move needs an email id and a folder name"}
	}
	ref, err := c.mail.Ref(ctx, args[0])
	if err != nil {
		return err
	}
	if err := c.mail.MoveMessage(ctx, ref, args[1]); err != nil {
		return err
	}
	return c.emit(map[string]any{"moved": map[string]string{"id": numericID(ref), "to": args[1]}}, func(w io.Writer) {
		fmt.Fprintf(w, "Moved email %s to %s.\n", numericID(ref), args[1])
	})
}

// ---- skill and doctor

func (c *cli) cmdSkill(ctx context.Context, args []string) error {
	if len(args) > 0 {
		return usageError{"skill takes no arguments"}
	}
	_, err := io.WriteString(c.out, skill.AppleMail)
	return err
}

func (c *cli) cmdDoctor(ctx context.Context, args []string) error {
	if len(args) > 0 {
		return usageError{"doctor takes no arguments"}
	}
	r := c.doctor(ctx)
	return c.emit(map[string]any{"doctor": r}, func(w io.Writer) { printDoctor(w, r) })
}

// cmdSaveFolders shows where --save may write. It only reads: the list is
// the owner's to change.
func (c *cli) cmdSaveFolders(ctx context.Context, args []string) error {
	if len(args) > 0 {
		return usageError{"save-folders takes no arguments"}
	}
	r := c.saveFolders()
	return c.emit(r, func(w io.Writer) { printSaveFolders(w, r) })
}

func printSaveFolders(w io.Writer, r mail.SaveFolderReport) {
	var unused []mail.SaveFolderStatus
	fmt.Fprintln(w, "Attachments can be saved in these folders, or in a folder inside one. Files can be attached to a draft from the same folders:")
	usable := 0
	for _, f := range r.Folders {
		if !f.Usable {
			unused = append(unused, f)
			continue
		}
		usable++
		note := ""
		if f.Default {
			note = "  (used when --dir is not given)"
		}
		fmt.Fprintf(w, "  %s%s\n", f.Path, note)
	}
	if usable == 0 {
		fmt.Fprintln(w, "  none: nothing can be saved right now")
	}
	if len(unused) > 0 {
		fmt.Fprintln(w, "Not used:")
		for _, f := range unused {
			fmt.Fprintf(w, "  %s: %s\n", f.Path, f.Problem)
		}
	}
	if r.ListProblem != "" {
		fmt.Fprintf(w, "Problem: %s. Only the first folder is used until the owner of this Mac fixes the list.\n", r.ListProblem)
	}
	if r.ProtectedProblem != "" {
		fmt.Fprintf(w, "Problem: %s. Nothing is saved or attached until the owner of this Mac fixes it.\n", r.ProtectedProblem)
	}
	fmt.Fprintln(w, "The owner of this Mac chooses the list. Do not change it yourself.")
}

// ---- small helpers

func isoTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func localTime(iso string) string {
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return iso
	}
	return t.Local().Format("2006-01-02 15:04")
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

func humanSize(n int64) string {
	if n <= 0 {
		return ""
	}
	return mail.HumanSize(n)
}

// saveFolders is where attachments may be saved: Downloads, and the folders
// the owner of this Mac added to the list, never in a folder that stays
// closed (see mail.SaveFolders). home must be the real home folder. With
// none, saving is off.
func saveFolders(home string) mail.SaveFolders {
	if home == "" {
		return mail.SaveFolders{}
	}
	return mail.SaveFolders{
		Home:      home,
		Default:   filepath.Join(home, "Downloads"),
		List:      filepath.Join(home, "Library", "Application Support", "apple-mail-mcp", "save-folders.json"),
		Protected: mail.DefaultProtectedFile,
	}
}

// friendly turns raw Mail scripting errors into what to do about them.
func friendly(msg, name string) string {
	switch {
	case strings.Contains(msg, "(-1743)"):
		return "this app is not allowed to control Mail. Run `" + name + " doctor` to see where to allow it"
	case strings.Contains(msg, "message_not_found"):
		return "that email was not found: it may have moved or been deleted. Search again for its new id"
	case strings.Contains(msg, "account_not_found:"):
		return "no such account. Run `" + name + " accounts`"
	case strings.Contains(msg, "mailbox_not_found:"), strings.Contains(msg, "target_mailbox_not_found:"):
		return "no such folder. Run `" + name + " folders`"
	case strings.HasPrefix(msg, "osascript failed"):
		if i := strings.LastIndex(msg, "execution error: "); i >= 0 {
			return "Apple Mail said: " + strings.TrimSpace(msg[i+len("execution error: "):])
		}
	}
	return msg
}
