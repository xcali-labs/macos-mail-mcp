package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
)

// The batch commands: clean-up of one inbox that only runs after the owner
// pressed the button in a window this tool opens on the Mac.

const batchHelp = `apple-mail batch propose <trash|move|read|unread> --account A [words] [--filter F] [--to Folder [--create]] [--max N]
apple-mail batch propose restore [--batch ID]
apple-mail batch run <proposal id>
apple-mail batch log [N] [--full ID]

propose changes nothing: it says how many emails of that account's inbox may be
in the batch, shows examples and lists what is left alone. run opens a window
on this Mac and acts only when the owner presses the button there. Trash is the
account's own Trash folder. This tool erases nothing, but the mail service
empties Trash after a while (30 days on Gmail); until then restore puts a
Trash batch back in the inbox.

move --to <Folder> --create makes a folder that does not exist: propose says so,
the window says so in its own words, and the folder is made at the top level of
the account only after the owner pressed the button, just before the move. The
name is 1 to 60 characters, with no / \ or :, and is never a special folder
(inbox, sent, drafts, trash, junk, archive, all mail).`

type batchFlags struct {
	account string
	filter  string
	to      string
	batch   string
	full    string
	max     int
	create  bool
}

func registerBatchFlags(fs *flag.FlagSet, f *batchFlags) {
	fs.StringVar(&f.account, "account", "", "The one account the batch is in, by name")
	fs.StringVar(&f.filter, "filter", "", "Gmail-style filter; it must name a sender, a subject or a word")
	fs.StringVar(&f.to, "to", "", "For move: the folder of that account, by its exact name")
	fs.StringVar(&f.batch, "batch", "", "For restore: the batch to put back (default: the last Trash batch)")
	fs.StringVar(&f.full, "full", "", "For log: one batch with every email")
	fs.BoolVar(&f.create, "create", false, "For move: make the folder (top level of the account) if it does not exist; the window says so and it is made only after the owner's click")
	fs.IntVar(&f.max, "max", 0, "For propose: at most this many emails, the oldest (1 to 500, default 500)")
}

type batchItemRow struct {
	ID      string `json:"id"`
	Date    string `json:"date"`
	From    string `json:"from"`
	Subject string `json:"subject"`
	Status  string `json:"status,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

func batchItem(it mail.BatchItem) batchItemRow {
	return batchItemRow{ID: it.ID, Date: isoTime(it.Date), From: it.From, Subject: it.Subject, Status: it.Status}
}

type batchProposalView struct {
	ID        string             `json:"id"`
	Action    mail.BatchAction   `json:"action"`
	Account   string             `json:"account"`
	To        string             `json:"to,omitempty"`
	NewFolder bool               `json:"new_folder,omitempty"`
	Path      string             `json:"path,omitempty"` // inbox, or label (a Gmail account: Mail's own inbox list decides)
	Filter    string             `json:"filter,omitempty"`
	RestoreOf string             `json:"restore_of,omitempty"`
	Expires   string             `json:"expires,omitempty"`
	Count     int                `json:"count"`
	More      bool               `json:"more"`
	Senders   []mail.BatchSender `json:"senders"`
	Sample    []batchItemRow     `json:"sample"`
	KeptBack  []batchItemRow     `json:"kept_back"`
	KeptCount int                `json:"kept_back_count"`
	Archived  int                `json:"archived_not_touched,omitempty"` // label path: matching emails not in the inbox, not touched
	Next      string             `json:"next"`
}

type batchRecordView struct {
	ID        string           `json:"id"`
	Time      string           `json:"time"`
	State     string           `json:"state"`
	Action    mail.BatchAction `json:"action"`
	Account   string           `json:"account"`
	To        string           `json:"to,omitempty"`
	NewFolder bool             `json:"new_folder,omitempty"`
	Folder    string           `json:"folder_result,omitempty"` // created, existed, failed or unsure
	Path      string           `json:"path,omitempty"`
	Archived  int              `json:"archived_not_touched,omitempty"`
	Filter    string           `json:"filter,omitempty"`
	RestoreOf string           `json:"restore_of,omitempty"`
	Count     int              `json:"count"`
	Done      int              `json:"done"`
	Missing   int              `json:"missing"`
	Failed    int              `json:"failed"`
	Unsure    bool             `json:"unsure"`
	Note      string           `json:"note,omitempty"`
	Emails    []batchItemRow   `json:"emails,omitempty"`
}

const batchKeptInView = 20

func (c *cli) cmdBatch(ctx context.Context, args []string) error {
	if c.batch == nil {
		return usageError{"batch is not available here"}
	}
	if len(args) == 0 {
		return usageError{"batch needs propose, run or log. Run `" + c.name + " help batch`."}
	}
	var f batchFlags
	fs := flag.NewFlagSet("batch", flag.ContinueOnError)
	registerBatchFlags(fs, &f)
	pos, err := parseArgs(fs, args[1:])
	if err != nil {
		return err
	}
	switch args[0] {
	case "propose":
		return c.batchPropose(ctx, f, pos)
	case "run":
		if len(pos) != 1 || f != (batchFlags{}) { // includes --create
			return usageError{"batch run takes one proposal id and nothing else"}
		}
		return c.batchRun(ctx, pos[0])
	case "log":
		return c.batchLog(f, pos)
	}
	return usageError{fmt.Sprintf("unknown batch command %q: use propose, run or log", args[0])}
}

func (c *cli) batchPropose(ctx context.Context, f batchFlags, pos []string) error {
	if len(pos) == 0 {
		return usageError{"batch propose needs an action: trash, move, read, unread or restore"}
	}
	if f.full != "" {
		return usageError{"--full is for batch log"}
	}
	action := mail.BatchAction(strings.ToLower(pos[0]))
	filter := f.filter
	if len(pos) > 1 {
		filter = strings.TrimSpace(quoteWords(pos[1:]) + " " + filter)
	}
	most := 500
	if f.max != 0 {
		if f.max < 1 || f.max > 500 || action == mail.BatchRestore {
			return usageError{"--max is 1 to 500, and not for restore"}
		}
		most = f.max
	}
	if f.create && action != mail.BatchMove {
		return usageError{"--create is only for move"}
	}
	p, err := c.batch.ProposeCreating(ctx, action, f.account, filter, f.to, f.batch, most, f.create)
	if err != nil {
		return err
	}
	v := batchProposalView{
		ID: p.ID, Action: p.Action, Account: p.Account, To: p.Target, NewFolder: p.NewFolder, Path: p.Path, Filter: p.Filter, RestoreOf: p.RestoreOf,
		Count: p.Count, More: p.More, Senders: p.Senders, KeptCount: p.KeptCount, Archived: p.ArchivedCount,
		Sample: []batchItemRow{}, KeptBack: []batchItemRow{},
	}
	if v.Senders == nil {
		v.Senders = []mail.BatchSender{}
	}
	for _, it := range p.Sample {
		v.Sample = append(v.Sample, batchItem(it))
	}
	for i, k := range p.Kept {
		if i == batchKeptInView {
			break
		}
		row := batchItem(k.BatchItem)
		row.Reason = k.Reason
		v.KeptBack = append(v.KeptBack, row)
	}
	if p.Count == 0 {
		v.Next = "Nothing was changed and nothing can be run: no email may be in this batch. Tell the owner what was left alone and why."
	} else {
		v.Expires = isoTime(p.Expires)
		v.Next = fmt.Sprintf("Nothing was changed yet. Show the owner the count, the senders and the examples. Only when the owner says yes, run `%s batch run %s`: a window on the Mac then asks them to confirm.", c.name, p.ID)
		if p.More {
			which := "oldest"
			if p.Path == "label" {
				which = "newest"
			}
			v.Next += fmt.Sprintf(" More emails match: this batch holds the %s %d.", which, p.Count)
		}
		if p.NewFolder {
			v.Next = fmt.Sprintf("The folder %q does not exist in %s and will be created (top level of the account) after the owner confirms in the window. ", oneLine(p.Target), p.Account) + v.Next
		}
	}
	return c.emit(map[string]any{"proposal": v}, func(w io.Writer) {
		fmt.Fprintf(w, "Proposal %s: %s %d emails in %s", orDash(v.ID), v.Action, v.Count, v.Account)
		if v.To != "" {
			fmt.Fprintf(w, " -> %s", oneLine(v.To))
		}
		fmt.Fprintln(w)
		if v.NewFolder {
			fmt.Fprintf(w, "The folder %s does not exist yet: it will be created after the owner confirms.\n", clip(oneLine(v.To), 60))
		}
		for _, s := range v.Senders {
			fmt.Fprintf(w, "  %d from %s\n", s.Count, clip(oneLine(s.From), 60))
		}
		if len(v.Sample) > 0 {
			fmt.Fprintln(w, "Examples:")
			for _, r := range v.Sample {
				fmt.Fprintf(w, "  %s  %s\n", localTime(r.Date), clip(oneLine(r.Subject), 64))
			}
		}
		if v.Archived > 0 {
			fmt.Fprintf(w, "Archived, not in the inbox and not touched: %d\n", v.Archived)
		}
		if v.KeptCount > 0 {
			fmt.Fprintf(w, "Left alone: %d\n", v.KeptCount)
			for _, r := range v.KeptBack {
				fmt.Fprintf(w, "  %s  %s  (%s)\n", localTime(r.Date), clip(oneLine(r.Subject), 48), r.Reason)
			}
		}
		if v.Path == "label" {
			fmt.Fprintln(w, "This Gmail account is read through Mail's own list of its inbox: only emails in that list are in the batch.")
		}
		fmt.Fprintln(w, v.Next)
	})
}

func orDash(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

func recordView(r mail.BatchRecord, withEmails bool) batchRecordView {
	v := batchRecordView{
		ID: r.ID, Time: isoTime(r.Time), State: r.State, Action: r.Action, Account: r.Account, To: r.Target, NewFolder: r.NewFolder, Folder: r.FolderResult, Path: r.Path, Archived: r.ArchivedCount,
		Filter: r.Filter, RestoreOf: r.RestoreOf, Count: r.Count, Done: r.Done, Missing: r.Missing, Failed: r.Failed, Unsure: r.Unsure,
	}
	switch {
	case r.NewFolder && r.State == "finished" && r.FolderResult != "created" && r.FolderResult != "existed":
		v.Note = "The new folder could not be made (" + orDash(r.FolderResult) + "), so nothing was moved. Look in Mail before doing anything more."
	case r.State != "finished":
		v.Note = "This batch started and its result was never written: look in Mail before doing anything more."
	case r.Unsure:
		v.Note = "Apple Mail did not answer in time for part of this batch, so some emails may or may not have been changed. Look in Mail before repeating anything."
	case r.Done < r.Count:
		v.Note = fmt.Sprintf("%d of %d were not changed (missing: no longer in that folder).", r.Count-r.Done, r.Count)
	}
	if withEmails {
		for _, it := range r.Items {
			v.Emails = append(v.Emails, batchItem(it))
		}
	}
	return v
}

func printRecord(w io.Writer, v batchRecordView) {
	fmt.Fprintf(w, "%s  %s  %s %d of %d in %s", v.ID, localTime(v.Time), v.Action, v.Done, v.Count, v.Account)
	if v.To != "" {
		fmt.Fprintf(w, " -> %s", oneLine(v.To))
	}
	fmt.Fprintln(w)
	if v.Note != "" {
		fmt.Fprintln(w, "  Note: "+v.Note)
	}
	for _, r := range v.Emails {
		fmt.Fprintf(w, "  %-8s %s  %s  %s\n", r.Status, localTime(r.Date), clip(oneLine(r.From), 30), clip(oneLine(r.Subject), 56))
	}
}

func (c *cli) batchRun(ctx context.Context, id string) error {
	rec, err := c.batch.Run(ctx, id)
	if err != nil && rec.ID == "" {
		return err
	}
	v := recordView(rec, false)
	if err != nil {
		v.Note = strings.TrimSpace(v.Note + " " + err.Error())
	}
	return c.emit(map[string]any{"batch": v}, func(w io.Writer) {
		fmt.Fprintln(w, "The owner confirmed in the window.")
		printRecord(w, v)
		if v.Action == mail.BatchTrash && v.Done > 0 {
			fmt.Fprintf(w, "To put them back while Trash still holds them: %s batch propose restore --batch %s\n", c.name, v.ID)
		}
	})
}

func (c *cli) batchLog(f batchFlags, pos []string) error {
	if f.account != "" || f.filter != "" || f.to != "" || f.batch != "" || f.max != 0 || f.create {
		return usageError{"batch log takes a number and --full <id> only"}
	}
	n := 10
	if len(pos) > 1 {
		return usageError{"batch log takes one number"}
	}
	if len(pos) == 1 {
		v, err := strconv.Atoi(pos[0])
		if err != nil || v < 1 || v > 200 {
			return usageError{"batch log takes a number from 1 to 200"}
		}
		n = v
	}
	if f.full != "" {
		n = 0
	}
	recs, err := c.batch.Log(n)
	if err != nil {
		return err
	}
	out := []batchRecordView{}
	for i := len(recs) - 1; i >= 0; i-- { // newest first
		if f.full != "" && recs[i].ID != f.full {
			continue
		}
		out = append(out, recordView(recs[i], f.full != ""))
	}
	if f.full != "" && len(out) == 0 {
		return fmt.Errorf("the log has no batch %s", oneLine(f.full))
	}
	return c.emit(map[string]any{"batches": out}, func(w io.Writer) {
		if len(out) == 0 {
			fmt.Fprintln(w, "No batch has run yet.")
			return
		}
		for _, v := range out {
			printRecord(w, v)
		}
	})
}
