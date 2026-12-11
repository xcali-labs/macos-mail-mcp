package mail

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// FilterHelp lists the filter operators ParseFilter understands, Gmail style.
const FilterHelp = `from:<text>  to:<text>  cc:<text>  subject:<text>  filename:<text>
before:<yyyy/mm/dd>  after:<yyyy/mm/dd>  newer_than:<N>d|w|m|y  older_than:<N>d|w|m|y
has:attachment  is:unread  is:read  is:flagged (is:starred)
Bare words must each appear in the subject, the sender or the preview.
Quote values with spaces: subject:"tax documents".`

// ErrBadFilter marks a filter the caller wrote wrong.
var ErrBadFilter = errors.New("bad filter")

// ParseFilter adds a Gmail-style filter to q. now anchors newer_than and
// older_than; dates are local days, as Mail shows them.
func ParseFilter(filter string, q *SearchQuery, now time.Time) error {
	tokens, err := splitFilter(filter)
	if err != nil {
		return err
	}
	for _, tok := range tokens {
		op, val, isOp := strings.Cut(tok.text, ":")
		if tok.quoted || !isOp || !looksLikeOperator(op) {
			q.Words = append(q.Words, tok.text)
			continue
		}
		op = strings.ToLower(op)
		if val == "" {
			return fmt.Errorf("%w: %q has no value", ErrBadFilter, tok.text)
		}
		switch op {
		case "from":
			q.SenderContains = val
		case "to":
			q.To = val
		case "cc":
			q.Cc = val
		case "subject":
			q.SubjectContains = val
		case "filename":
			q.Filename = val
		case "before", "after":
			day, err := parseDay(val, now.Location())
			if err != nil {
				return err
			}
			if op == "after" {
				q.DateFrom = &day
			} else {
				end := day.Add(-time.Second)
				q.DateTo = &end
			}
		case "newer_than", "older_than":
			t, err := relativeDate(val, now)
			if err != nil {
				return err
			}
			if op == "newer_than" {
				q.DateFrom = &t
			} else {
				q.DateTo = &t
			}
		case "has":
			if strings.ToLower(val) != "attachment" {
				return fmt.Errorf("%w: has:%s is not supported, only has:attachment", ErrBadFilter, val)
			}
			q.HasAttachment = true
		case "is":
			switch strings.ToLower(val) {
			case "unread":
				q.UnreadOnly = true
			case "read":
				q.ReadOnly = true
			case "flagged", "starred":
				q.FlaggedOnly = true
			default:
				return fmt.Errorf("%w: is:%s is not supported (unread, read, flagged)", ErrBadFilter, val)
			}
		default:
			return fmt.Errorf("%w: %q is not a supported operator. Supported:\n%s", ErrBadFilter, op+":", FilterHelp)
		}
	}
	if q.UnreadOnly && q.ReadOnly {
		return fmt.Errorf("%w: is:unread and is:read cannot both apply", ErrBadFilter)
	}
	return nil
}

type filterToken struct {
	text   string
	quoted bool // the whole token was in quotes: a phrase, never an operator
}

// splitFilter splits on spaces outside quotes. A quote right after "op:"
// quotes the value: subject:"a b" gives the token subject:a b.
func splitFilter(s string) ([]filterToken, error) {
	var out []filterToken
	var b strings.Builder
	inQuote, quotedWhole, started := false, false, false
	flush := func() {
		if started {
			out = append(out, filterToken{text: b.String(), quoted: quotedWhole})
		}
		b.Reset()
		inQuote, quotedWhole, started = false, false, false
	}
	for _, r := range s {
		switch {
		case r == '"':
			if !started {
				quotedWhole = true
			}
			started = true
			inQuote = !inQuote
		case (r == ' ' || r == '\t' || r == '\n') && !inQuote:
			flush()
		default:
			started = true
			b.WriteRune(r)
		}
	}
	if inQuote {
		return nil, fmt.Errorf("%w: a quote is not closed", ErrBadFilter)
	}
	flush()
	var kept []filterToken
	for _, t := range out {
		if strings.TrimSpace(t.text) != "" {
			kept = append(kept, t)
		}
	}
	return kept, nil
}

// looksLikeOperator keeps words such as "10:30" or an address with a port
// from being read as operators.
func looksLikeOperator(op string) bool {
	if op == "" {
		return false
	}
	for _, r := range op {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_') {
			return false
		}
	}
	return true
}

func parseDay(s string, loc *time.Location) (time.Time, error) {
	for _, layout := range []string{"2006/01/02", "2006-01-02", "2006/1/2", "2006-1-2"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("%w: %q is not a date, use yyyy/mm/dd", ErrBadFilter, s)
}

func relativeDate(s string, now time.Time) (time.Time, error) {
	if len(s) < 2 {
		return time.Time{}, fmt.Errorf("%w: %q needs a number and d, w, m or y, for example 7d", ErrBadFilter, s)
	}
	n, err := strconv.Atoi(s[:len(s)-1])
	if err != nil || n < 0 {
		return time.Time{}, fmt.Errorf("%w: %q needs a number and d, w, m or y, for example 7d", ErrBadFilter, s)
	}
	switch strings.ToLower(s[len(s)-1:]) {
	case "d":
		return now.AddDate(0, 0, -n), nil
	case "w":
		return now.AddDate(0, 0, -7*n), nil
	case "m":
		return now.AddDate(0, -n, 0), nil
	case "y":
		return now.AddDate(-n, 0, 0), nil
	}
	return time.Time{}, fmt.Errorf("%w: %q needs a number and d, w, m or y, for example 7d", ErrBadFilter, s)
}

// NeedsIndex says whether a query uses anything the slow Mail engine cannot
// do. Those searches are refused rather than quietly answered wrong.
func (q SearchQuery) NeedsIndex() bool {
	return q.To != "" || q.Cc != "" || len(q.Words) > 0 || q.HasAttachment || q.Filename != "" ||
		q.ReadOnly || q.FlaggedOnly || q.Offset > 0 || q.Ascending
}
