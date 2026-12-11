package mail

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Sender counts for one account: how many emails each address sent.
//
// It is read only and asks the index through SearchMessages, so it meets the
// same XCOM gate as `search`, and it never reads a message source. The broker
// gives at most 50 rows a call and starts a call at row 450 at the latest, so
// 500 rows is the most one date window can show. To see more, the walk moves
// the end date of the window down to the oldest row it has seen and starts
// again at row 0. A search with no text filter is only served with a read or
// unread flag and a window of at most 31 days; then the walk goes month by
// month, once for read and once for unread mail (together they are all mail).

const (
	// SendersDefaultRows is how many emails a run looks at unless told.
	SendersDefaultRows = 5000
	// SendersMaxRows is the most a caller may ask for: every 50 rows cost one
	// search at the broker.
	SendersMaxRows = 20000

	// One call never makes more searches than this, however little mail there is:
	// the broker allows 240 an hour to every caller together, and a walk by
	// month costs two searches a month of history (review F1, 2026-11-29).
	sendersMaxSearches  = 60
	sendersMonthDays    = 30 // a window of a search with no text filter
	sendersEmptyMonths  = 6  // empty months in a row that end a walk with no filter (two searches each)
	sendersPagesPerWalk = brokerMaxOffset/brokerMaxLimit + 1
)

// SenderSearcher is what the walk needs: the client's search.
type SenderSearcher interface {
	SearchMessages(ctx context.Context, q SearchQuery) (SearchResult, error)
}

// SenderRow is one address with what it sent.
type SenderRow struct {
	Address string    `json:"address"`
	Name    string    `json:"name"`
	Count   int       `json:"count"`
	Oldest  time.Time `json:"oldest"`
	Newest  time.Time `json:"newest"`
}

// SenderReport is the answer. Partial says the counts cover only the mail
// newer than Reached.
type SenderReport struct {
	Senders  []SenderRow
	Rows     int // emails counted
	Searches int
	Partial  bool
	Reached  time.Time // set when Partial: every email newer than this is counted
	Reason   string    // set when Partial
	// AllMail says the rows came from a Gmail account's All Mail folder: the
	// count is of all the account's mail, not of the inbox. A Gmail inbox is a
	// label with no rows of its own in the index.
	AllMail bool
}

// Longest address (RFC 5321) and display name this tool passes on. Mail text is
// untrusted: what is longer, or does not print, is not shown.
const (
	senderAddressMax = 254
	senderNameMax    = 80
)

// senderParts splits a From value into a lower-case address and a display name
// cleaned for printing. A value with no single address, an address that is too
// long or has a character that does not print, gives "".
func senderParts(from string) (address, name string) {
	from = strings.TrimSpace(from)
	address = senderAddress(from)
	if address == "" || len(address) > senderAddressMax {
		return "", ""
	}
	for _, r := range address {
		if !unicode.IsPrint(r) || unicode.IsSpace(r) {
			return "", ""
		}
	}
	if i := strings.LastIndex(from, "<"); i > 0 {
		name = strings.TrimSpace(from[:i])
		name = strings.Trim(name, `"`)
		name = strings.TrimSpace(name)
	}
	if strings.Count(from, "@") > 1 {
		return "", ""
	}
	return address, cleanText(name, senderNameMax, false)
}

type senderWalk struct {
	s        SenderSearcher
	q        SearchQuery // the filter and the account; no dates, no paging
	maxRows  int
	seen     map[string]bool
	by       map[string]*SenderRow
	rows     int
	allMail  bool
	searches int
	stopped  string // why the walk ended early, "" while it goes on
}

func (w *senderWalk) budgetLeft() bool {
	switch {
	case w.rows >= w.maxRows:
		w.stopped = fmt.Sprintf("the row budget of %d emails was used up", w.maxRows)
	case w.searches >= sendersMaxSearches:
		w.stopped = fmt.Sprintf("the limit of %d searches was reached", sendersMaxSearches)
	}
	return w.stopped == ""
}

func (w *senderWalk) add(m MessageSummary) {
	if w.seen[m.ID] {
		return
	}
	w.seen[m.ID] = true
	w.rows++
	if rest, ok := underGmailPrefix(m.Mailbox); ok && isAllMail(rest) {
		w.allMail = true
	}
	addr, name := senderParts(m.Sender)
	r := w.by[addr]
	if r == nil {
		r = &SenderRow{Address: addr, Oldest: m.Date, Newest: m.Date}
		w.by[addr] = r
	}
	r.Count++
	if m.Date.Before(r.Oldest) {
		r.Oldest = m.Date
	}
	if m.Date.After(r.Newest) {
		r.Newest = m.Date
	}
	if r.Name == "" {
		r.Name = name
	}
}

// pass is the result of walking one window.
type pass struct {
	done   bool      // the window was read to its end
	oldest time.Time // the oldest email seen (zero if none)
}

// walk reads one window newest first, in rounds of at most 500 rows. from and
// to are the ends of the window (to nil: no end). flag is "", "read" or
// "unread".
func (w *senderWalk) walk(ctx context.Context, from, to *time.Time, flag string) (pass, error) {
	var p pass
	cursor := to
	for {
		newRows := 0
		var oldestRound time.Time
		for page := 0; page < sendersPagesPerWalk; page++ {
			if !w.budgetLeft() {
				return p, nil
			}
			q := w.q
			q.DateFrom, q.DateTo = from, cursor
			q.Limit, q.Offset, q.Ascending = brokerMaxLimit, page*brokerMaxLimit, false
			q.ReadOnly, q.UnreadOnly = flag == "read", flag == "unread"
			res, err := w.s.SearchMessages(ctx, q)
			w.searches++
			if err != nil {
				// What was counted is real, so a spent search budget (240 an
				// hour) or a broker too busy to answer ends the walk as a
				// partial answer. With nothing counted, or for any other
				// refusal (off, no access, a bad request), the error stands.
				var refused ErrBrokerRefused
				if errors.As(err, &refused) && w.rows > 0 {
					switch refused.Code {
					case "budget":
						w.stopped = "the XCOM search budget ran out"
						if refused.RetryAfter > 0 {
							w.stopped += fmt.Sprintf(" (try again in %d s)", int(refused.RetryAfter/time.Second))
						}
						return p, nil
					case "unavailable":
						w.stopped = "the XCOM Broker could not answer (" + refused.Code + ")"
						return p, nil
					}
				}
				return p, err
			}
			if res.Engine != "index" || res.Fallback {
				return p, errors.New("the mail index is not available now, so senders cannot be counted. Run `apple-mail doctor`.")
			}
			for _, m := range res.Messages {
				if !w.seen[m.ID] {
					newRows++
				}
				w.add(m)
				if oldestRound.IsZero() || m.Date.Before(oldestRound) {
					oldestRound = m.Date
				}
				if p.oldest.IsZero() || m.Date.Before(p.oldest) {
					p.oldest = m.Date
				}
			}
			if !res.More || len(res.Messages) == 0 {
				p.done = true
				return p, nil
			}
		}
		// 500 rows read and more are left: move the end of the window down.
		if newRows == 0 || oldestRound.IsZero() {
			w.stopped = "more than 500 emails carry the same date and time, so the walk by date cannot get past them"
			return p, nil
		}
		next := oldestRound // inclusive: mail of the same second is read again and skipped
		cursor = &next
	}
}

// CountSenders counts the senders of the emails q selects in one account. q
// holds the account, an optional folder and the filter; q.DateFrom and
// q.DateTo bound the dates. It looks at no more than maxRows emails and says
// when the answer is partial and up to which date it reached.
func CountSenders(ctx context.Context, s SenderSearcher, q SearchQuery, maxRows int, now time.Time) (SenderReport, error) {
	var rep SenderReport
	if strings.TrimSpace(q.Account) == "" {
		return rep, errors.New("senders needs one account: name it with --in <Account> or <Account:Folder>")
	}
	if maxRows < 1 || maxRows > SendersMaxRows {
		return rep, fmt.Errorf("the row budget is 1 to %d", SendersMaxRows)
	}
	w := &senderWalk{s: s, maxRows: maxRows, seen: map[string]bool{}, by: map[string]*SenderRow{}}
	after, before := q.DateFrom, q.DateTo
	w.q = q
	w.q.DateFrom, w.q.DateTo, w.q.Offset, w.q.Limit = nil, nil, 0, 0

	// is:read and is:unread are the caller's: the walk asks for that flag only.
	if q.ReadOnly && q.UnreadOnly {
		return rep, errors.New("is:read and is:unread together match nothing")
	}
	flag, flags := "", []string{"read", "unread"}
	switch {
	case q.ReadOnly:
		flag, flags = "read", []string{"read"}
	case q.UnreadOnly:
		flag, flags = "unread", []string{"unread"}
	}
	var reached time.Time // every email newer than this is counted
	var err error
	if hasTextFilter(q) {
		var p pass
		if p, err = w.walk(ctx, after, before, flag); err == nil && !p.done {
			reached = orTime(p.oldest, before, now)
		}
	} else {
		reached, err = w.walkMonths(ctx, after, before, now, flags)
	}
	if err != nil {
		return rep, err
	}
	rep.Rows, rep.Searches, rep.AllMail = w.rows, w.searches, w.allMail
	if w.stopped != "" {
		rep.Partial, rep.Reason, rep.Reached = true, w.stopped, reached
	}
	for _, r := range w.by {
		rep.Senders = append(rep.Senders, *r)
	}
	sort.Slice(rep.Senders, func(i, j int) bool {
		a, b := rep.Senders[i], rep.Senders[j]
		switch {
		case a.Count != b.Count:
			return a.Count > b.Count
		case !a.Newest.Equal(b.Newest):
			return a.Newest.After(b.Newest)
		}
		return a.Address < b.Address
	})
	return rep, nil
}

func orTime(t time.Time, fallback *time.Time, now time.Time) time.Time {
	switch {
	case !t.IsZero():
		return t
	case fallback != nil:
		return *fallback
	}
	return now
}

// walkMonths serves a search with no text filter: windows of 30 days, newest
// first, each read for read and then for unread mail. It returns the date up
// to which every email is counted when the walk stopped early.
func (w *senderWalk) walkMonths(ctx context.Context, after, before *time.Time, now time.Time, flags []string) (time.Time, error) {
	end := now
	if before != nil {
		end = *before
	}
	empty := 0
	for {
		start := end.Add(-sendersMonthDays * 24 * time.Hour)
		if after != nil && !start.After(*after) {
			start = *after
		}
		winFrom, winTo := start, end
		rowsBefore := w.rows
		covered := []time.Time{}
		for i, flag := range flags {
			p, err := w.walk(ctx, &winFrom, &winTo, flag)
			if err != nil {
				return time.Time{}, err
			}
			if p.done {
				covered = append(covered, winFrom) // this pass covers the whole window
				continue
			}
			// Stopped inside this pass: it covers down to the oldest row seen,
			// or nothing of this window when it saw none.
			covered = append(covered, orTime(p.oldest, &winTo, now))
			if i < len(flags)-1 {
				covered = append(covered, winTo) // the next flag was never started
			}
			break
		}
		if w.stopped != "" {
			reached := covered[0]
			for _, c := range covered {
				if c.After(reached) {
					reached = c
				}
			}
			return reached, nil
		}
		if after != nil && !start.After(*after) {
			return time.Time{}, nil // the window reached the start date: all counted
		}
		if w.rows == rowsBefore {
			empty++
		} else {
			empty = 0
		}
		if empty >= sendersEmptyMonths {
			w.stopped = fmt.Sprintf("%d empty months in a row were found, so older mail was not looked for", sendersEmptyMonths)
			return start, nil
		}
		end = start.Add(-time.Second) // windows do not share a second
	}
}
