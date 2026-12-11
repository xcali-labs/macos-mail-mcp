package mail

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	defaultMailbox = "INBOX"
	maxSearchLimit = 200
)

// AppleScript payload format:
// - records are joined by ASCII RS (0x1e)
// - fields within each record are joined by ASCII US (0x1f)
// - list-valued fields are joined by ASCII GS (0x1d)

func quoteAS(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// quoteASPath quotes a file path for AppleScript and never changes it: the
// path that was checked is, byte for byte, the path Mail gets. It refuses a
// path that is not valid UTF-8 or holds a control character (C0 including tab,
// CR and LF, DEL, C1 including U+0085) or U+2028 or U+2029. quoteAS would drop
// such a character, so a folder named "\x01.." would become ".." in what Mail
// is handed. Only \ and " are escaped.
func quoteASPath(path string) (string, error) {
	if !utf8.ValidString(path) {
		return "", errors.New("the path is not valid text")
	}
	var b strings.Builder
	b.Grow(len(path) + 2)
	b.WriteByte('"')
	for _, r := range path {
		if pathRuneRefused(r) {
			return "", fmt.Errorf("the path has the character %U in it", r)
		}
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String(), nil
}

// pathRuneRefused is a character no attached path may hold anywhere: a control
// character, or a line or paragraph separator.
func pathRuneRefused(r rune) bool {
	return unicode.IsControl(r) || r == 0x2028 || r == 0x2029
}

func quoteASMultiline(s string) string {
	normalized := strings.ReplaceAll(s, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	parts := strings.Split(normalized, "\n")
	if len(parts) == 0 {
		return quoteAS("")
	}
	quoted := make([]string, 0, len(parts))
	for _, p := range parts {
		quoted = append(quoted, quoteAS(p))
	}
	return strings.Join(quoted, " & linefeed & ")
}

func asPrelude() string {
	return strings.TrimSpace(`
set fieldSep to (character id 31)
set recordSep to (character id 30)
set listSep to (character id 29)
set subSep to (character id 28)
`) + "\n"
}

// asCleanHandler is a top-level handler that removes the four separator
// characters from text an outsider controls (an attachment name), so a
// crafted name cannot split a record. Call it with "my clean(t)".
const asCleanHandler = `on clean(t)
	set oldDelims to AppleScript's text item delimiters
	set AppleScript's text item delimiters to {character id 28, character id 29, character id 30, character id 31}
	set parts to text items of t
	set AppleScript's text item delimiters to ""
	set t to parts as text
	set AppleScript's text item delimiters to oldDelims
	return t
end clean
`

// findMessageBlock locates one message by numeric id, using Mail's direct
// by-id reference: a "whose id is" query scans the mailbox and takes minutes in
// a large one. "message id" cannot be written because it parses as a property,
// so the raw class code is used. Runs inside a `tell
// application "Mail"` block. It expects messageIDText, messageIDNum,
// accountName and mailboxName to be set, and leaves the message in msg.
const findMessageBlock = `	set msg to missing value
	if accountName is "local" then
		repeat with mb in every mailbox
			try
				if (name of mb as text) is mailboxName then
					set matches to {}
					set cand to «class mssg» id messageIDNum of mb
					if (id of cand) is messageIDNum then set end of matches to cand
					if (count of matches) > 0 then
						set msg to item 1 of matches
						exit repeat
					end if
				end if
			end try
		end repeat
	end if
	if accountName is not "" then
		if exists account accountName then
			set accountList to {account accountName}
		else
			set accountList to {}
		end if
	else
		set accountList to every account
	end if

	repeat with acc in accountList
		if mailboxName is not "" then
			set candidateMailboxes to {}
			try
				set end of candidateMailboxes to (mailbox mailboxName of acc)
			end try
			if (count of candidateMailboxes) is 0 then
				repeat with mb in every mailbox of acc
					try
						if (name of mb as text) is mailboxName then
							set end of candidateMailboxes to mb
							exit repeat
						end if
					end try
				end repeat
			end if
			if (count of candidateMailboxes) is 0 then
				repeat with mb in every mailbox of acc
					try
						set mbName to (name of mb as text)
						ignoring case
							if (mbName contains mailboxName) or (mailboxName contains mbName) then
								set end of candidateMailboxes to mb
								exit repeat
							end if
						end ignoring
					end try
				end repeat
			end if
			repeat with mb in candidateMailboxes
				try
					set matches to {}
					set cand to «class mssg» id messageIDNum of mb
					if (id of cand) is messageIDNum then set end of matches to cand
				on error
					set matches to {}
				end try
				if (count of matches) > 0 then
					set msg to item 1 of matches
					exit repeat
				end if
			end repeat
		else
			try
				set inboxMatches to {}
				set cand to «class mssg» id messageIDNum of inbox of acc
				if (id of cand) is messageIDNum then set end of inboxMatches to cand
			on error
				set inboxMatches to {}
			end try
			if (count of inboxMatches) > 0 then
				set msg to item 1 of inboxMatches
			else
				repeat with mb in every mailbox of acc
					try
						set matches to {}
						set cand to «class mssg» id messageIDNum of mb
						if (id of cand) is messageIDNum then set end of matches to cand
					on error
						set matches to {}
					end try
					if (count of matches) > 0 then
						set msg to item 1 of matches
						exit repeat
					end if
				end repeat
			end if
		end if
		if msg is not missing value then
			exit repeat
		end if
	end repeat
	if msg is missing value then
		error "message_not_found:" & messageIDText
	end if
`

// asDateHandlers are top-level AppleScript handlers. stamp() returns a date as
// "Y-M-D-S" (S = seconds since local midnight) because AppleScript integers stop
// at 536870911, so seconds since 1970 cannot be coerced to an integer.
// mkDate() builds a local date from the same parts. Call both with "my".
const asDateHandlers = `on stamp(dt)
	if dt is missing value then return ""
	return ((year of dt) as text) & "-" & ((month of dt as integer) as text) & "-" & ((day of dt) as text) & "-" & ((time of dt) as text)
end stamp

on mkDate(y, m, d, s)
	set dt to current date
	set day of dt to 1
	set year of dt to y
	set month of dt to m
	set day of dt to d
	set time of dt to s
	return dt
end mkDate
`

// searchScanLimit is how many of the newest messages of a mailbox one search
// looks through by default; maxScanLimit is the most a caller may ask for.
const (
	searchScanLimit = 5000
	maxScanLimit    = 50000
	searchPageSize  = 250
	searchFirstPage = 60
	// searchTimeBudgetSeconds stops a search early (reported as truncated)
	// well before the osascript timeout.
	searchTimeBudgetSeconds = 45
)

func asDateLiteral(t *time.Time) string {
	if t == nil {
		return "missing value"
	}
	l := t.In(time.Local)
	secs := l.Hour()*3600 + l.Minute()*60 + l.Second()
	return fmt.Sprintf("my mkDate(%d, %d, %d, %d)", l.Year(), int(l.Month()), l.Day(), secs)
}

func buildListAccountsScript() string {
	return asPrelude() + strings.TrimSpace(`
tell application "Mail"
	set namesList to name of every account
end tell
if (count of namesList) is 0 then
	return ""
end if
set outText to ""
repeat with i from 1 to (count of namesList)
	if i > 1 then set outText to outText & recordSep
	set outText to outText & (item i of namesList as text)
end repeat
return outText
`)
}

func buildAccountIDsScript() string {
	return asPrelude() + strings.TrimSpace(`
tell application "Mail"
	set idList to id of every account
	set nameList to name of every account
end tell
set outText to ""
repeat with i from 1 to (count of idList)
	if i > 1 then set outText to outText & recordSep
	set outText to outText & (item i of idList as text) & fieldSep & (item i of nameList as text)
end repeat
return outText
`)
}

func buildOwnAddressesScript() string {
	return asPrelude() + strings.TrimSpace(`
set outText to ""
tell application "Mail"
	repeat with acc in every account
		repeat with a in (get email addresses of acc)
			if outText is not "" then set outText to outText & recordSep
			set outText to outText & (a as text)
		end repeat
	end repeat
end tell
return outText
`)
}

func buildListMailboxesScript(account string) string {
	return asPrelude() + fmt.Sprintf(strings.TrimSpace(`
set accountName to %s

tell application "Mail"
	if not (exists account accountName) then
		error "account_not_found:" & accountName
	end if
	set rows to {}
	repeat with mb in every mailbox of account accountName
		set row to (name of mb as text) & fieldSep & ((unread count of mb) as text)
		set end of rows to row
	end repeat
end tell
if (count of rows) is 0 then
	return ""
end if
set outText to ""
repeat with i from 1 to (count of rows)
	if i > 1 then set outText to outText & recordSep
	set outText to outText & (item i of rows as text)
end repeat
return outText
`), quoteAS(account))
}

func buildSearchMessagesScript(q SearchQuery) string {
	mailbox := q.Mailbox
	if mailbox == "" {
		mailbox = defaultMailbox
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}

	// Every filter runs in plain AppleScript over bulk-fetched property lists
	// of the newest messages. Mail's "whose" queries build the full match list
	// first and hang on large mailboxes; one bulk fetch per property is fast.
	scan := q.ScanLimit
	if scan <= 0 {
		scan = searchScanLimit
	}
	if scan > maxScanLimit {
		scan = maxScanLimit
	}
	unreadOnly := "false"
	if q.UnreadOnly {
		unreadOnly = "true"
	}

	return asPrelude() + asDateHandlers + fmt.Sprintf(strings.TrimSpace(`
set accountName to %s
set mailboxName to %s
set maxResults to %d
set scanLimit to %d
set pageSize to %d
set firstPageSize to %d
set timeBudget to %d
set senderNeedle to %s
set subjectNeedle to %s
set unreadOnly to %s
set dateFrom to %s
set dateTo to %s

tell application "Mail"
	if not (exists account accountName) then
		error "account_not_found:" & accountName
	end if
	set acc to account accountName
	set targetMailbox to missing value
	ignoring case
		if mailboxName is "inbox" then
			try
				set targetMailbox to inbox of acc
			end try
		end if
	end ignoring
	if targetMailbox is missing value then
		try
			set targetMailbox to mailbox mailboxName of acc
		end try
	end if
	if targetMailbox is missing value then
		repeat with mb in every mailbox of acc
			try
				set mbName to (name of mb as text)
				ignoring case
					if (mbName is mailboxName) or (mbName contains mailboxName) or (mailboxName contains mbName) then
						set targetMailbox to mb
						exit repeat
					end if
				end ignoring
			end try
		end repeat
	end if
	if targetMailbox is missing value then
		error "mailbox_not_found:" & mailboxName
	end if
	set mailboxSize to count of messages of targetMailbox
end tell
set n to mailboxSize
if n > scanLimit then set n to scanLimit
set startTime to current date
set truncated to false
set scanned to 0

set rows to {}
set collectedCount to 0
set pageStart to 1
set thisPage to firstPageSize
repeat while pageStart <= n and collectedCount < maxResults
	if ((current date) - startTime) > timeBudget then
		set truncated to true
		exit repeat
	end if
	set pageEnd to pageStart + thisPage - 1
	if pageEnd > n then set pageEnd to n
	set pageCount to pageEnd - pageStart + 1
	-- Fetch only the properties a filter needs (each read costs Mail ~8 ms per
	-- message); the rest is read later for matching messages only.
	tell application "Mail"
		if unreadOnly then set readList to read status of messages pageStart thru pageEnd of targetMailbox
		if senderNeedle is not "" then set senderList to sender of messages pageStart thru pageEnd of targetMailbox
		if subjectNeedle is not "" then set subjList to subject of messages pageStart thru pageEnd of targetMailbox
		if (dateFrom is not missing value) or (dateTo is not missing value) then set dateList to date received of messages pageStart thru pageEnd of targetMailbox
	end tell
	set matchIdx to {}
	repeat with i from 1 to pageCount
		if (count of matchIdx) + collectedCount >= maxResults then exit repeat
		set keep to true
		try
			if unreadOnly then
				if item i of readList then set keep to false
			end if
			if keep and senderNeedle is not "" then
				if ((item i of senderList) as text) does not contain senderNeedle then set keep to false
			end if
			if keep and subjectNeedle is not "" then
				if ((item i of subjList) as text) does not contain subjectNeedle then set keep to false
			end if
			if keep and ((dateFrom is not missing value) or (dateTo is not missing value)) then
				set d to item i of dateList
				if d is missing value then
					set keep to false
				else
					if dateFrom is not missing value then
						if d < dateFrom then set keep to false
					end if
					if dateTo is not missing value then
						if d > dateTo then set keep to false
					end if
				end if
			end if
		on error
			set keep to false
		end try
		if keep then set end of matchIdx to (pageStart + i - 1)
	end repeat
	tell application "Mail"
		repeat with k in matchIdx
			try
				set msg to message (k as integer) of targetMailbox
				set msgDate to missing value
				try
					set msgDate to date received of msg
				end try
				set row to (id of msg as text) & fieldSep & (subject of msg as text) & fieldSep & (sender of msg as text) & fieldSep & (my stamp(msgDate)) & fieldSep & ((read status of msg) as text) & fieldSep & mailboxName
				set end of rows to row
				set collectedCount to collectedCount + 1
			end try
		end repeat
	end tell
	set scanned to pageEnd
	set pageStart to pageEnd + 1
	set thisPage to pageSize
end repeat
set outText to "META" & fieldSep & (scanned as text) & fieldSep & (mailboxSize as text) & fieldSep & (truncated as text)
repeat with i from 1 to (count of rows)
	set outText to outText & recordSep & (item i of rows as text)
end repeat
return outText
`), quoteAS(q.Account), quoteAS(mailbox), limit, scan, searchPageSize, searchFirstPage, searchTimeBudgetSeconds, quoteAS(q.SenderContains), quoteAS(q.SubjectContains), unreadOnly, asDateLiteral(q.DateFrom), asDateLiteral(q.DateTo))
}

func buildGetMessageScript(messageID, account, mailbox string, includeBody bool) string {
	includeBodyValue := "false"
	if includeBody {
		includeBodyValue = "true"
	}
	return asPrelude() + asDateHandlers + asCleanHandler + fmt.Sprintf(strings.TrimSpace(`
set messageIDText to %s
set messageIDNum to (messageIDText as integer)
set includeBody to %s
set accountName to %s
set mailboxName to %s

tell application "Mail"
`+findMessageBlock+`	set recipList to address of every to recipient of msg
	set ccList to address of every cc recipient of msg
	set msgID to (id of msg as text)
	set msgSubject to (subject of msg as text)
	set msgSender to (sender of msg as text)
	set msgDateValue to missing value
	try
		set msgDateValue to date received of msg
	end try
	if msgDateValue is missing value then
		try
			set msgDateValue to date sent of msg
		end try
	end if
	set msgUnixDate to my stamp(msgDateValue)
	set msgMailbox to (name of mailbox of msg as text)
	set msgRead to ((read status of msg) as text)
	set msgFlagged to ((flagged status of msg) as text)
	set msgBody to ""
	if includeBody then
		try
			set msgBody to (content of msg as text)
		on error
			set msgBody to ""
		end try
	end if
	set msgHeaderID to ""
	try
		set msgHeaderID to (message id of msg) as text
	end try
	set attRows to ""
	try
		set attList to every mail attachment of msg
		repeat with i from 1 to (count of attList)
			set att to item i of attList
			set attName to ""
			try
				set attName to (name of att as text)
			end try
			set attType to ""
			try
				set attType to (MIME type of att as text)
			end try
			set attSize to ""
			try
				set attSize to ((file size of att) as text)
			end try
			if i > 1 then set attRows to attRows & listSep
			set attRows to attRows & (i as text) & subSep & (my clean(attName)) & subSep & (my clean(attType)) & subSep & attSize
		end repeat
	end try
end tell
if (count of recipList) is 0 then
	set recips to ""
else
	set recips to ""
	repeat with i from 1 to (count of recipList)
		if i > 1 then set recips to recips & listSep
		set recips to recips & (item i of recipList as text)
	end repeat
end if
if (count of ccList) is 0 then
	set ccRecips to ""
else
	set ccRecips to ""
	repeat with i from 1 to (count of ccList)
		if i > 1 then set ccRecips to ccRecips & listSep
		set ccRecips to ccRecips & (item i of ccList as text)
	end repeat
end if
set row to msgID & fieldSep & msgSubject & fieldSep & msgSender & fieldSep & recips & fieldSep & ccRecips & fieldSep & msgUnixDate & fieldSep & msgBody & fieldSep & msgMailbox & fieldSep & msgRead & fieldSep & msgFlagged & fieldSep & attRows & fieldSep & (my clean(msgHeaderID))
return row
`), quoteAS(messageID), includeBodyValue, quoteAS(account), quoteAS(mailbox))
}

// buildAttachmentScript reads one attachment's details from Mail's own list,
// and the message's raw source, which holds the attachment's bytes. It
// changes nothing and writes no file. The source comes last because it can
// contain any character. sameBefore counts earlier attachments with the same
// name, so the right one of several "image001.png" is picked.
func buildAttachmentScript(messageID, account, mailbox string, number int) string {
	return asPrelude() + asCleanHandler + fmt.Sprintf(strings.TrimSpace(`
set messageIDText to %s
set messageIDNum to (messageIDText as integer)
set accountName to %s
set mailboxName to %s
set attNumber to %d

tell application "Mail"
`+findMessageBlock+`	set attList to every mail attachment of msg
	set attCount to count of attList
	if attNumber > attCount then
		error "attachment_not_found:" & (attCount as text)
	end if
	set att to item attNumber of attList
	set attName to ""
	try
		set attName to (name of att as text)
	end try
	set attType to ""
	try
		set attType to (MIME type of att as text)
	end try
	set attDownloaded to "true"
	try
		set attDownloaded to ((downloaded of att) as text)
	end try
	set sameBefore to 0
	repeat with i from 1 to (attNumber - 1)
		try
			if (name of (item i of attList) as text) is attName then set sameBefore to sameBefore + 1
		end try
	end repeat
	set msgSource to ""
	try
		set msgSource to (source of msg as text)
	end try
end tell
return (attCount as text) & fieldSep & (my clean(attName)) & fieldSep & (my clean(attType)) & fieldSep & attDownloaded & fieldSep & (sameBefore as text) & fieldSep & msgSource
`), quoteAS(messageID), quoteAS(account), quoteAS(mailbox), number)
}

// buildDraftScript creates a new outgoing message and saves it unsent in
// Drafts. This fork has no send path: the person presses Send in Mail.
func buildDraftScript(input ComposeInput) string {
	return buildDraftScriptWith(input, nil)
}

// buildDraftScriptWith is buildDraftScript with files on the draft. With no
// plan the script is the one this fork has always made. With a plan it also
// looks the saved draft up in Drafts and gives back the files Mail holds.
func buildDraftScriptWith(input ComposeInput, plan *attachPlan) string {
	toList := makeAppleScriptAddressLoop("to recipients", input.To)
	ccList := makeAppleScriptAddressLoop("cc recipients", input.CC)

	// Outgoing messages have no account property: the account is chosen by
	// setting the sender to that account's first address.
	accountSnippet := ""
	if input.Account != "" {
		accountSnippet = fmt.Sprintf(`
	if not (exists account %s) then
		error "account_not_found:" & %s
	end if
	set senderAddress to item 1 of (get email addresses of account %s)
`, quoteAS(input.Account), quoteAS(input.Account), quoteAS(input.Account))
	}
	senderProp := ""
	if input.Account != "" {
		senderProp = ", sender:senderAddress"
	}

	if plan == nil {
		return asPrelude() + fmt.Sprintf(strings.TrimSpace(`
set subjectText to %s
set contentText to %s

tell application "Mail"%s
	set newMessage to make new outgoing message with properties {visible:false, subject:subjectText, content:contentText%s}
	tell newMessage
%s
%s
	end tell
	save newMessage
	return (id of newMessage as text)
end tell
`), quoteAS(input.Subject), quoteASMultiline(input.Body), accountSnippet, senderProp, toList, ccList)
	}

	return asPrelude() + asCleanHandler + asDraftHandlers + fmt.Sprintf(strings.TrimSpace(`
set subjectText to %s
set contentText to %s
set beforeIDs to my draftIDs(subjectText)

tell application "Mail"%s
	set newMessage to make new outgoing message with properties {visible:false, subject:subjectText, content:contentText%s}
	tell newMessage
%s
%s
%s
	end tell
	delay %d
end tell
%s
return statusText & fieldSep & found
`), quoteAS(input.Subject), quoteASMultiline(input.Body), accountSnippet, senderProp, toList, ccList,
		attachLines(plan), plan.delaySeconds(), draftSaveLoop("newMessage", len(plan.files)))
}

// attachLines is one "make new attachment" line per file. It writes the path
// as it was stored at the check (plannedFile.Quoted, made by quoteASPath) and
// quotes nothing itself, so no path reaches Mail that did not go through
// quoteASPath. A file with no stored path gets an empty one, which Mail
// refuses.
func attachLines(plan *attachPlan) string {
	var b strings.Builder
	for i, f := range plan.files {
		if i > 0 {
			b.WriteString("\n")
		}
		quoted := f.Quoted
		if quoted == "" {
			quoted = `""`
		}
		b.WriteString("\t\tmake new attachment with properties {file name:(POSIX file ")
		b.WriteString(quoted)
		b.WriteString(")} at after the last paragraph")
	}
	return b.String()
}

// asDraftHandlers are the handlers a draft with files uses. draftIDs lists the
// drafts with a subject; findDraft looks for one that was not there before and
// holds at least wantCount files, for up to waitSeconds; seenDraft gives the
// files of a new draft whatever it holds. Rows are "name US size GS", and a
// result is "draft id US rows" or "". A handler cannot see the script's own
// variables, so the separators are made again here. The names go through
// clean(), so a name cannot split a row.
const asDraftHandlers = `on draftIDs(subjectText)
	tell application "Mail"
		try
			if subjectText is "" then return (id of every message of drafts mailbox)
			return (id of every message of drafts mailbox whose subject is subjectText)
		on error
			return {}
		end try
	end tell
end draftIDs

on rowsOf(d)
	set subSep to (character id 28)
	set listSep to (character id 29)
	set rowText to ""
	tell application "Mail"
		repeat with a in (mail attachments of d)
			set sz to "-1"
			try
				set sz to (file size of a) as text
			end try
			set nm to ""
			try
				set nm to (name of a as text)
			end try
			set rowText to rowText & (my clean(nm)) & subSep & sz & listSep
		end repeat
	end tell
	return rowText
end rowsOf

on findDraft(subjectText, beforeIDs, wantCount, waitSeconds)
	repeat waitSeconds times
		tell application "Mail"
			try
				set ds to (every message of drafts mailbox whose subject is subjectText)
				repeat with d in ds
					if beforeIDs does not contain (id of d) then
						if (count of mail attachments of d) >= wantCount then
							return ((id of d) as text) & (character id 31) & (my rowsOf(d))
						end if
					end if
				end repeat
			end try
		end tell
		delay 1
	end repeat
	return ""
end findDraft

on seenDraft(subjectText, beforeIDs)
	tell application "Mail"
		try
			set ds to (every message of drafts mailbox whose subject is subjectText)
			repeat with d in ds
				if beforeIDs does not contain (id of d) then
					return ((id of d) as text) & (character id 31) & (my rowsOf(d))
				end if
			end repeat
		end try
	end tell
	return ""
end seenDraft
`

// draftSaveLoop saves the outgoing message ref, looks for the saved draft, and
// saves again if its files are not all there yet, at most draftMaxSaves times
// in all. The second save replaces the draft (a new id, the old one is gone):
// there is never a second copy. It leaves statusText (found: all files seen,
// partial: a draft with fewer files, none: no draft seen) and found
// ("id US rows").
func draftSaveLoop(ref string, wantCount int) string {
	return fmt.Sprintf(strings.TrimSpace(`
set found to ""
set saveCount to 0
repeat while saveCount < %d
	set saveCount to saveCount + 1
	tell application "Mail" to save %s
	set found to my findDraft(subjectText, beforeIDs, %d, %d)
	if found is not "" then exit repeat
end repeat
set statusText to "found"
if found is "" then
	set statusText to "partial"
	set found to my seenDraft(subjectText, beforeIDs)
end if
if found is "" then
	set statusText to "none"
	set found to fieldSep
end if
`), draftMaxSaves, ref, wantCount, draftPerSaveWait)
}

// buildReplyTargetScript reads who a message came from and its Reply-To,
// changing nothing, so a reply to a different address can be refused first.
func buildReplyTargetScript(messageID, account, mailbox string) string {
	return asPrelude() + fmt.Sprintf(strings.TrimSpace(`
set messageIDText to %s
set messageIDNum to (messageIDText as integer)
set accountName to %s
set mailboxName to %s

tell application "Mail"
`+findMessageBlock+`	set senderAddress to ""
	try
		set senderAddress to (extract address from (sender of msg))
	end try
	set replyAddress to ""
	try
		set replyAddress to (extract address from (reply to of msg))
	end try
	return senderAddress & fieldSep & replyAddress
end tell
`), quoteAS(messageID), quoteAS(account), quoteAS(mailbox))
}

// buildReplyDraftScript makes Mail's own reply to a message (so it threads,
// with Re: subject and reply headers), puts the new text above a quoted copy
// of the original, saves it unsent in Drafts, and returns where it is addressed.
// It never replies to all.
func buildReplyDraftScript(messageID, account, mailbox, body string) string {
	return buildReplyDraftScriptWith(messageID, account, mailbox, body, nil)
}

// replyBuildBlock reads the original and makes Mail's own reply to it, with
// the new text above the quoted copy. It leaves replyMsg.
const replyBuildBlock = `	set origContent to ""
	try
		set origContent to (content of msg as text)
	end try
	set origSender to ""
	try
		set origSender to (sender of msg as text)
	end try
	set origDate to ""
	try
		set origDate to ((date received of msg) as text)
	end try
	set quotedText to ""
	repeat with p in (paragraphs of origContent)
		set quotedText to quotedText & "> " & (p as text) & linefeed
	end repeat
	set replyMsg to reply msg opening window false reply to all false
	set content of replyMsg to replyText & linefeed & linefeed & origDate & ", " & origSender & ":" & linefeed & quotedText
`

// buildReplyDraftScriptWith is buildReplyDraftScript with files on the reply.
// With no plan the script is the one this fork has always made. With a plan it
// also looks the saved draft up in Drafts and gives back the files Mail holds,
// after the recipients, as "recipients US status US id US rows".
func buildReplyDraftScriptWith(messageID, account, mailbox, body string, plan *attachPlan) string {
	if plan != nil {
		return asPrelude() + asCleanHandler + asDraftHandlers + fmt.Sprintf(strings.TrimSpace(`
set messageIDText to %s
set messageIDNum to (messageIDText as integer)
set accountName to %s
set mailboxName to %s
set replyText to %s
set beforeIDs to my draftIDs("")

tell application "Mail"
`+findMessageBlock+replyBuildBlock+`	tell replyMsg
%s
	end tell
	delay %d
	set subjectText to (subject of replyMsg)
	set toList to address of every to recipient of replyMsg
	set ccList to address of every cc recipient of replyMsg
end tell
%s
set outText to ""
repeat with a in toList
	if outText is not "" then set outText to outText & listSep
	set outText to outText & (a as text)
end repeat
repeat with a in ccList
	if outText is not "" then set outText to outText & listSep
	set outText to outText & (a as text)
end repeat
return outText & fieldSep & statusText & fieldSep & found
`), quoteAS(messageID), quoteAS(account), quoteAS(mailbox), quoteASMultiline(body),
			attachLines(plan), plan.delaySeconds(), draftSaveLoop("replyMsg", len(plan.files)))
	}
	return asPrelude() + fmt.Sprintf(strings.TrimSpace(`
set messageIDText to %s
set messageIDNum to (messageIDText as integer)
set accountName to %s
set mailboxName to %s
set replyText to %s

tell application "Mail"
`+findMessageBlock+replyBuildBlock+`	save replyMsg
	set toList to address of every to recipient of replyMsg
	set ccList to address of every cc recipient of replyMsg
end tell
set outText to ""
repeat with a in toList
	if outText is not "" then set outText to outText & listSep
	set outText to outText & (a as text)
end repeat
repeat with a in ccList
	if outText is not "" then set outText to outText & listSep
	set outText to outText & (a as text)
end repeat
return outText
`), quoteAS(messageID), quoteAS(account), quoteAS(mailbox), quoteASMultiline(body))
}

// buildMoveMessageScript moves one message to another mailbox of the same
// account. The target must match a mailbox name exactly: no fuzzy matching.
func buildMoveMessageScript(messageID, account, mailbox, target string) string {
	return asPrelude() + fmt.Sprintf(strings.TrimSpace(`
set messageIDText to %s
set messageIDNum to (messageIDText as integer)
set accountName to %s
set mailboxName to %s
set targetName to %s

tell application "Mail"
`+findMessageBlock+`	if accountName is "local" then
		set candidateBoxes to every mailbox
	else
		set candidateBoxes to every mailbox of (account of (mailbox of msg))
	end if
	set targetMailbox to missing value
	repeat with mb in candidateBoxes
		if (name of mb as text) is targetName then
			set targetMailbox to mb
			exit repeat
		end if
	end repeat
	if targetMailbox is missing value then
		error "target_mailbox_not_found:" & targetName
	end if
	move msg to targetMailbox
	return "moved"
end tell
`), quoteAS(messageID), quoteAS(account), quoteAS(mailbox), quoteAS(target))
}

// buildMarkMessageScript marks one message read or unread in Apple Mail.
func buildMarkMessageScript(messageID, account, mailbox string, read bool) string {
	readVal := "false"
	if read {
		readVal = "true"
	}
	return asPrelude() + fmt.Sprintf(strings.TrimSpace(`
set messageIDText to %s
set messageIDNum to (messageIDText as integer)
set accountName to %s
set mailboxName to %s

tell application "Mail"
`+findMessageBlock+`	set read status of msg to %s
	return "marked"
end tell
`), quoteAS(messageID), quoteAS(account), quoteAS(mailbox), readVal)
}

func buildUnreadCountScript(account string) string {
	accountFilter := ""
	if account != "" {
		accountFilter = fmt.Sprintf(`
	if not (exists account %s) then
		error "account_not_found:" & %s
	end if
	set accountList to {account %s}
`, quoteAS(account), quoteAS(account), quoteAS(account))
	}

	if accountFilter == "" {
		accountFilter = "\n\tset accountList to every account\n"
	}

	return asPrelude() + strings.TrimSpace(fmt.Sprintf(`
set rows to {}
set totalUnread to 0

tell application "Mail"%s
	repeat with acc in accountList
		repeat with mb in every mailbox of acc
			set unreadCount to unread count of mb
			set totalUnread to totalUnread + unreadCount
			set row to (name of acc as text) & fieldSep & (name of mb as text) & fieldSep & (unreadCount as text)
			set end of rows to row
		end repeat
	end repeat
end tell
if (count of rows) is 0 then
	return totalUnread as text
end if
set rowsText to ""
repeat with i from 1 to (count of rows)
	if i > 1 then set rowsText to rowsText & recordSep
	set rowsText to rowsText & (item i of rows as text)
end repeat
return (totalUnread as text) & recordSep & rowsText
`, accountFilter))
}

func makeAppleScriptAddressLoop(recipientKind string, addrs []string) string {
	if len(addrs) == 0 {
		return ""
	}
	var b strings.Builder
	for i, addr := range addrs {
		name := "a" + strconv.Itoa(i)
		b.WriteString("\n\t\tset ")
		b.WriteString(name)
		b.WriteString(" to ")
		b.WriteString(quoteAS(addr))
		b.WriteString("\n\t\tmake new ")
		b.WriteString(strings.TrimSuffix(recipientKind, "s"))
		b.WriteString(" at end of ")
		b.WriteString(recipientKind)
		b.WriteString(" with properties {address:")
		b.WriteString(name)
		b.WriteString("}")
	}
	return b.String()
}
