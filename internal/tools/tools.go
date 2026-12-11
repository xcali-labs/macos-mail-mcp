package tools

import (
	"context"
	"log/slog"
	"time"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type MailClient interface {
	ListAccounts(ctx context.Context) ([]mail.Account, error)
	ListMailboxes(ctx context.Context, account string) ([]mail.Mailbox, error)
	SearchMessages(ctx context.Context, q mail.SearchQuery) (mail.SearchResult, error)
	GetMessage(ctx context.Context, messageID string, includeBody bool) (mail.Message, error)
	CreateDraft(ctx context.Context, input mail.ComposeInput) (mail.DraftResult, error)
	ReplyDraft(ctx context.Context, input mail.ReplyInput) (mail.ReplyResult, error)
	ForwardDraft(ctx context.Context, input mail.ForwardInput) (mail.DraftResult, error)
	MoveMessage(ctx context.Context, messageID, targetMailbox string) error
	MarkMessage(ctx context.Context, messageID string, read bool) error
	CopyToClipboard(ctx context.Context, text string) (string, error)
	GetUnreadCount(ctx context.Context, account string) (mail.UnreadCounts, error)
	GetProfile() (mail.Profile, error)
	SaveVoice(ctx context.Context, voice string) error
	ContactProfile(ctx context.Context, contact string) (mail.ContactProfileResult, error)
	SaveContactProfile(ctx context.Context, contact, note string) error
	Remember(ctx context.Context, text string) (mail.Rule, error)
	Forget(number int) error
	SampleSentMail(ctx context.Context, page int) ([]mail.SentSample, error)
	ReadAttachment(ctx context.Context, messageID string, number, start int) (mail.AttachmentText, error)
	SaveAttachment(ctx context.Context, messageID string, number int) (mail.SavedAttachment, error)
}

type RegisterOptions struct {
	ReadOnly  bool
	WriteOnly bool
	Logger    *slog.Logger
}

type ToolDoc struct {
	Name        string
	Params      string
	Description string
}

func Register(server *mcp.Server, client MailClient, opts RegisterOptions) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	// Reads and writes run as separate servers so the client can pre-approve
	// reads and still ask for every write: its approval is per server.
	if !opts.WriteOnly {
		registerAccountsTools(server, client, opts.Logger)
		registerMessageTools(server, client, opts.Logger)
		registerAttachmentReadTools(server, client, opts.Logger)
	}
	if !opts.ReadOnly {
		registerComposeTools(server, client, opts.Logger)
		registerAttachmentSaveTools(server, client, opts.Logger)
	}
}

func ToolDocs(readOnly, writeOnly bool) []ToolDoc {
	var docs []ToolDoc
	if !writeOnly {
		docs = append(docs,
			ToolDoc{Name: "list_accounts", Params: "none", Description: "List account names configured in Mail.app."},
			ToolDoc{Name: "list_mailboxes", Params: "account (string, required)", Description: "List mailboxes for an account with unread counts."},
			ToolDoc{Name: "search_messages", Params: "account, mailbox, sender_contains, subject_contains, unread_only, date_from, date_to, limit, scan_limit", Description: "Find emails across accounts and folders."},
			ToolDoc{Name: "get_message", Params: "message_id (required), include_body", Description: "Get message metadata, a numbered attachment list and optionally full body (cut at 20,000 characters)."},
			ToolDoc{Name: "read_attachment", Params: "message_id, number, start", Description: "Read the text of one attachment (PDF, Word, RTF, ODT, HTML, text, CSV, calendar, contact, attached email), 20,000 characters at a time."},
			ToolDoc{Name: "get_unread_count", Params: "account (optional)", Description: "Get total and per-mailbox unread counts."},
			ToolDoc{Name: "get_profile", Params: "none", Description: "Read the writing profile, contact profiles and taught preferences."},
			ToolDoc{Name: "contact_profile", Params: "contact (string, required)", Description: "Inspect how the user writes to one person (language, greeting, formality, sign-off, addresses) from saved notes and Sent/Inbox history. `addresses` holds only addresses the user has written to; others go in `not_written_to`, and a stranger's email is marked `from_stranger`."},
			ToolDoc{Name: "sample_sent_mail", Params: "page", Description: "Read a sample of the user's own words from sent mail."},
			ToolDoc{Name: "assistant_status", Params: "none", Description: "Say why the assistant or email is not working, in plain words, with the one thing to do."},
		)
	}
	if !readOnly {
		docs = append(docs,
			ToolDoc{Name: "create_draft", Params: "to, subject, body, cc, account, attachments, copy_attachments_from_message_id", Description: "Save a new email unsent in Drafts, to any valid address (the user checks it in Mail before sending), with files from Downloads or copied from another email if asked."},
			ToolDoc{Name: "reply_draft", Params: "message_id, body, attachments, copy_attachments_from_message_id", Description: "Save a quoted in-thread reply unsent in Drafts, with files if asked; returns its recipients. With files, a sender the user has never written to is named in a warning."},
			ToolDoc{Name: "forward_draft", Params: "message_id, to, cc, body, account, include_attachments, attachments", Description: "Save a forwarded email unsent in Drafts with the original message and its attachments."},
			ToolDoc{Name: "move_message", Params: "message_id, target_mailbox", Description: "Move one message to another mailbox (trash and junk refused)."},
			ToolDoc{Name: "mark_message", Params: "message_id, read", Description: "Mark one email read or unread. A security notice is never marked read."},
			ToolDoc{Name: "copy_to_clipboard", Params: "text", Description: "Copy drafted text to the macOS clipboard; the result holds the copied text."},
			ToolDoc{Name: "save_attachment", Params: "message_id, number", Description: "Save one attachment in Downloads, never replacing a file, marked as downloaded so macOS checks it before it runs."},
			ToolDoc{Name: "save_profile", Params: "profile", Description: "Save the writing profile."},
			ToolDoc{Name: "save_contact_profile", Params: "contact, profile", Description: "Save a language and tone profile for one contact. An address in it must be one the user has written to."},
			ToolDoc{Name: "remember", Params: "preference", Description: "Save one taught preference."},
			ToolDoc{Name: "forget", Params: "number", Description: "Delete one taught preference."},
		)
	}
	return docs
}

func startToolLog(logger *slog.Logger, name string) func() {
	started := time.Now()
	return func() {
		logger.Info("tool_call", slog.String("tool", name), slog.Duration("duration", time.Since(started)))
	}
}
