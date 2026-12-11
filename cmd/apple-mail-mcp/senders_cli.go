package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
)

// senders: who sent how much mail to one account. Read only.

const sendersHelp = `Counts the emails per sender address in ONE account (or one folder of it):
address, display name, count, oldest and newest date, most first. It reads the
mail index through the same search as "search", so it meets the same XCOM
switch, and it opens no email. The scope must name an account.

The index gives 50 rows a search, so a long answer is walked by date windows.
It stops after --max-rows emails (default 5000) and then says PARTIAL and up
to which date it reached: every email newer than that date is counted, older
ones are not. A filter with no sender, subject or word is walked month by
month; use after: to set where it ends.

Every 50 rows is one search, and XCOM allows 240 searches an hour to every caller
together. One call makes at most 60 searches and then stops as PARTIAL. A filter
with a sender, subject or word costs one search per 50 rows. A date range or no
filter goes month by month and costs two searches a month of history, however
little mail there is: only a text filter or a date range (after: and before:)
keeps a call small.`

type sendersFlags struct {
	in      string
	filter  string
	maxRows int
	top     int
}

const sendersDefaultTop = 100

func registerSendersFlags(fs *flag.FlagSet, f *sendersFlags) {
	fs.StringVar(&f.in, "in", "", "Scope: an account, or Account:Folder (required, must name an account)")
	fs.StringVar(&f.filter, "filter", "", "Gmail-style filter, for example \"after:2025/01/01 before:2026/01/01\"")
	fs.IntVar(&f.maxRows, "max-rows", mail.SendersDefaultRows, fmt.Sprintf("Look at no more than this many emails (1 to %d)", mail.SendersMaxRows))
	fs.IntVar(&f.top, "top", sendersDefaultTop, "Print at most this many senders (1 to 1000); the total is always given")
}

type senderOut struct {
	Address string `json:"address"`
	Name    string `json:"name"`
	Count   int    `json:"count"`
	Oldest  string `json:"oldest"`
	Newest  string `json:"newest"`
}

type sendersView struct {
	Account  string `json:"account"`
	Folder   string `json:"folder,omitempty"`
	Filter   string `json:"filter,omitempty"`
	Complete bool   `json:"complete"`
	Reached  string `json:"reached,omitempty"`
	Note     string `json:"note,omitempty"`
	// CountsAllMail and ScopeNote say what the count covers when that is not
	// what the scope seems to say: a Gmail account's mail is all in All Mail.
	CountsAllMail bool        `json:"counts_all_mail,omitempty"`
	ScopeNote     string      `json:"scope_note,omitempty"`
	Counted       int         `json:"emails_counted"`
	Searches      int         `json:"searches"`
	Total         int         `json:"senders_total"`
	Senders       []senderOut `json:"senders"`
}

func (c *cli) cmdSenders(ctx context.Context, args []string) error {
	var f sendersFlags
	fs := flag.NewFlagSet("senders", flag.ContinueOnError)
	registerSendersFlags(fs, &f)
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageError{"senders takes options only: --in <Account>, --filter, --max-rows, --top"}
	}
	if f.maxRows < 1 || f.maxRows > mail.SendersMaxRows {
		return usageError{fmt.Sprintf("--max-rows is 1 to %d", mail.SendersMaxRows)}
	}
	if f.top < 1 || f.top > 1000 {
		return usageError{"--top is 1 to 1000"}
	}
	if strings.TrimSpace(f.in) == "" {
		return usageError{"senders needs one account: --in <Account> or --in <Account:Folder>. Run `" + c.name + " accounts`."}
	}
	accounts, err := c.accounts(ctx)
	if err != nil {
		return err
	}
	var q mail.SearchQuery
	q.Account, q.Mailbox = mail.ResolveScope(f.in, accounts)
	if q.Account == "" {
		return usageError{fmt.Sprintf("%q names no account, and senders counts one account only. Run `%s accounts`.", f.in, c.name)}
	}
	q.MailboxExact = q.Mailbox != ""
	if err := mail.ParseFilter(f.filter, &q, c.now()); err != nil {
		return usageError{err.Error()}
	}
	rep, err := mail.CountSenders(ctx, c.mail, q, f.maxRows, c.now())
	if err != nil {
		return err
	}
	v := sendersView{
		Account: q.Account, Folder: q.Mailbox, Filter: strings.TrimSpace(f.filter), Complete: !rep.Partial,
		Counted: rep.Rows, Searches: rep.Searches, Total: len(rep.Senders), Senders: []senderOut{},
	}
	switch {
	case rep.AllMail:
		v.CountsAllMail = true
		v.ScopeNote = "This counts ALL mail of this Gmail account (All Mail: inbox, archive and every label, and Trash too), not only the inbox."
	case rep.Rows == 0 && q.Mailbox != "":
		v.ScopeNote = "No emails found in this folder. On a Gmail account a label such as INBOX holds no rows of its own in the index, so 0 does not mean the label is empty; count the whole account instead."
	}
	if rep.Partial {
		v.Reached = rep.Reached.Local().Format("2006-01-02")
		v.Note = fmt.Sprintf("The answer is partial: %s. Every email newer than %s is counted; older ones are not.", rep.Reason, v.Reached)
	}
	for i, s := range rep.Senders {
		if i == f.top {
			break
		}
		v.Senders = append(v.Senders, senderOut{Address: s.Address, Name: s.Name, Count: s.Count, Oldest: isoTime(s.Oldest), Newest: isoTime(s.Newest)})
	}
	return c.emit(v, func(w io.Writer) {
		if len(v.Senders) == 0 {
			fmt.Fprintln(w, "No emails found.")
		} else {
			tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "Count\tAddress\tName\tOldest\tNewest")
			for _, s := range v.Senders {
				addr := s.Address
				if addr == "" {
					addr = "(no address)"
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", s.Count, clip(oneLine(addr), 48), clip(oneLine(s.Name), 32), day(s.Oldest), day(s.Newest))
			}
			tw.Flush()
		}
		if v.Total > len(v.Senders) {
			fmt.Fprintf(w, "Showing %d of %d senders (--top).\n", len(v.Senders), v.Total)
		}
		fmt.Fprintf(w, "Counted %d emails in %d searches.\n", v.Counted, v.Searches)
		if v.ScopeNote != "" {
			fmt.Fprintln(w, v.ScopeNote)
		}
		if rep.Partial {
			fmt.Fprintf(w, "PARTIAL: %s. Every email newer than %s is counted; older ones are not.\n", rep.Reason, v.Reached)
		}
	})
}

// day shortens an ISO time to its local date.
func day(iso string) string {
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return iso
	}
	return t.Local().Format("2006-01-02")
}
