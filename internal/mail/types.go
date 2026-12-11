package mail

import "time"

const (
	FieldSep  = "\x1f" // Unit Separator
	RecordSep = "\x1e" // Record Separator
	ListSep   = "\x1d" // Group Separator
	SubSep    = "\x1c" // File Separator, inside one list item
)

type Account struct {
	Name string `json:"name"`
}

type Mailbox struct {
	Account     string `json:"account"`
	Name        string `json:"name"`
	UnreadCount int    `json:"unread_count"`
}

type MessageSummary struct {
	ID      string    `json:"id"`
	Subject string    `json:"subject"`
	Sender  string    `json:"sender"`
	Date    time.Time `json:"date"`
	Read    bool      `json:"read"`
	Mailbox string    `json:"mailbox"`
	Account string    `json:"account"`
	// Filled by the index engine only.
	Flagged       bool `json:"flagged,omitempty"`
	HasAttachment bool `json:"has_attachment,omitempty"`
}

type Message struct {
	ID          string       `json:"id"`
	Subject     string       `json:"subject"`
	Sender      string       `json:"sender"`
	Recipients  []string     `json:"recipients"`
	CC          []string     `json:"cc"`
	Date        time.Time    `json:"date"`
	Body        string       `json:"body"`
	BodyCut     bool         `json:"-"`
	Mailbox     string       `json:"mailbox"`
	Read        bool         `json:"read"`
	Flagged     bool         `json:"flagged"`
	Attachments []Attachment `json:"attachments"`
	// AttachmentsIncomplete is set when the email was read from its stored
	// source and Mail could not be asked for its own attachment list. The
	// attachments are then named as the source names them, every Number is 0,
	// and some may be missing (the source was cut, or Mail kept the email
	// without its attachments). They cannot be fetched by number from here.
	AttachmentsIncomplete bool `json:"attachments_incomplete,omitempty"`
	// FromBroker is set when the email was read from its stored source through
	// XCOM Broker. It is never sent as JSON.
	FromBroker bool `json:"-"`
	// FromAddress is the From address as the source parser read it, in lower
	// case: set only when the whole raw From header parsed as an address list
	// of exactly one mailbox. The scripting path, a From the parser cannot
	// read, two or more mailboxes and an empty header leave it empty. It, never
	// Sender, decides whether the user sent the email (sentByOwn). It is never
	// sent as JSON.
	FromAddress string `json:"-"`
	// MessageIDHeader is the RFC Message-ID, without angle brackets. It makes
	// a message:// link that opens the email in Apple Mail.
	MessageIDHeader string `json:"message_id_header,omitempty"`
	// Bulk is set when the stored source carries a newsletter marker (a
	// List-Unsubscribe or List-Id header). It is never sent as JSON.
	Bulk bool `json:"-"`
}

// Attachment is one file attached to a message, as Apple Mail lists it.
// Number is its place in Mail's list, starting at 1.
type Attachment struct {
	Number int    `json:"number"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Size   int64  `json:"size"`
}

// AttachmentText is the readable text of one attachment, or the reason there
// is none. Text holds one window of at most maxBodyRunes characters.
type AttachmentText struct {
	Name       string
	Type       string
	Kind       string // pdf, document, text, email, or what it is when it cannot be read
	Pages      int
	Text       string
	Start      int
	NextStart  int // 0 when there is no more text
	TotalChars int
	Unreadable string // why there is no text: picture, spreadsheet, scan, locked, empty, ...
}

// SavedAttachment says where an attachment was saved.
type SavedAttachment struct {
	Path string
	Name string
	Type string
	Size int
}

// SearchResult says how much of the mailbox a search covered, so the model can
// tell the user when older mail was not looked at.
type SearchResult struct {
	Messages    []MessageSummary
	Scanned     int
	MailboxSize int
	Truncated   bool
	Engine      string // "index" or "mail"
	More        bool   // more matches exist beyond the limit
	Fallback    bool   // the index was wanted but could not be used
}

type SearchQuery struct {
	Account         string
	Mailbox         string
	SenderContains  string
	SubjectContains string
	UnreadOnly      bool
	DateFrom        *time.Time
	DateTo          *time.Time
	Limit           int
	ScanLimit       int

	// The fields below need the index engine (see NeedsIndex).
	To            string   // any recipient (to, cc or bcc) contains this
	Cc            string   // a cc recipient contains this
	Words         []string // each in the subject, the sender or the preview
	HasAttachment bool
	Filename      string // an attachment name contains this
	ReadOnly      bool   // read messages only
	FlaggedOnly   bool
	Offset        int  // skip this many results (paging)
	Ascending     bool // oldest first
	MailboxExact  bool // Mailbox must equal the folder name or path, not merely contain it

	conversation int64 // set by Thread
}

type ComposeInput struct {
	To      []string
	Subject string
	Body    string
	CC      []string
	Account string
	// Attachments are full paths of files to put on the draft (see attach.go).
	Attachments []string
	// CopyAttachmentsFromMessageID copies attachments from an existing message
	// into the save folder and attaches them to this draft.
	CopyAttachmentsFromMessageID string
	// AllowNewRecipients lets CreateDraft save an unsent draft to a valid email
	// address the user has not sent mail to before, setting Warning instead of
	// refusing. The MCP tool sets it; the CLI draft command does not.
	AllowNewRecipients bool
}

type ReplyInput struct {
	MessageID                    string
	Body                         string
	Attachments                  []string
	CopyAttachmentsFromMessageID string
	// AllowNewRecipients: a reply with files to a sender the user has never
	// written to is saved with a warning (true, the MCP tool) or refused
	// (false, the CLI), as for create_draft and forward_draft.
	AllowNewRecipients bool
}

type ForwardInput struct {
	MessageID          string
	To                 []string
	CC                 []string
	Body               string
	Account            string
	Attachments        []string
	IncludeAttachments *bool
	AllowNewRecipients bool
}

// ReplyResult says where the saved draft is addressed.
type ReplyResult struct {
	ID         string
	Recipients []string
	Sender     string
	Warning    string
	// Attached is what Mail holds on the saved draft, when files were asked for.
	Attached []DraftFile
}

type UnreadCounts struct {
	Account   string         `json:"account,omitempty"`
	Total     int            `json:"total"`
	Mailboxes []MailboxCount `json:"mailboxes"`
}

type MailboxCount struct {
	Account string `json:"account"`
	Mailbox string `json:"mailbox"`
	Unread  int    `json:"unread"`
}
