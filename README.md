# macos-mail-mcp

> **Unofficial MCP server for Apple Mail on macOS.** Combines fast mailbox reading, attachment reading and safe, draft-only composing in a single static binary. Nothing in this codebase can send an email: every compose action saves an unsent draft in Apple Mail for the user to review and send.

[![CI](https://github.com/xcali-labs/macos-mail-mcp/actions/workflows/ci.yml/badge.svg)](https://github.com/xcali-labs/macos-mail-mcp/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/xcali-labs/macos-mail-mcp)](https://github.com/xcali-labs/macos-mail-mcp/releases)
[![License](https://img.shields.io/github/license/xcali-labs/macos-mail-mcp?cacheSeconds=300)](https://github.com/xcali-labs/macos-mail-mcp/blob/main/LICENSE)

**Version 0.13.3.** What changed since 0.3.1 is in [CHANGELOG.md](CHANGELOG.md).

## Why reading and drafting live in one repository and one binary

1. **Draft safety depends on read-engine context.**
   - `create_draft` queries the read-only Envelope Index to verify that every `to` and `cc` address is someone the user has already sent mail to, meaning a recipient of mail From one of their own addresses (preventing prompt-injected exfiltration to unknown addresses).
   - `reply_draft` reads the original message's `From` and `Reply-To` headers, creates a threaded quote in `Drafts`, and warns if the reply address differs from the sender or belongs to another organisation.
   - Voice and language onboarding (`sample_sent_mail`, `get_profile`, `save_profile`, `remember`, `forget`) samples the user's sent mail through the read engine to learn how they write drafts.
2. **One atomic binary, flexible MCP host permissions.**
   - Every Mac install deploys and verifies a single binary (`apple-mail-mcp`).
   - Pass `--read-only` to register only the 10 read tools, `--write-only` to register only the 11 draft/move/mark/save/profile-write tools, or neither flag to expose all 21 tools on one MCP server entry. Hosts that approve permissions per server (such as Jan) can point two server entries (`mail` and `mail-write`) at the same binary.
3. **No send path anywhere.**
   - Upstream's `send_email` and `mark_as_read` tools and the AppleScript `send` command are removed. `TestNoScriptCanSend` fails the build if a send command reappears anywhere in the repository.

## Command line (`apple-mail`)

The same binary is a command-line tool when called as `apple-mail` (the installer adds that name). It is built for people and for AI agents that have a shell, such as Claude Code or Codex. `apple-mail skill` prints the agent guide.

```sh
apple-mail doctor                                        # permissions and speed, and what to fix
apple-mail search invoice --filter "has:attachment newer_than:30d"
apple-mail search --filter "from:alice is:unread" --in Work
apple-mail read 112424                                   # headers, message:// link, attachments, whole text
apple-mail thread 112424                                 # the whole conversation, Sent included
apple-mail attachment 112424 1 --text                    # PDF, Word, RTF, ODT, HTML, text, CSV, calendar, email
apple-mail attachment 112424 1 --save                    # into ~/Downloads, never replacing a file
apple-mail draft --reply-to 112424 --body "Thanks, Friday works."
apple-mail search --filter "from:alice" --json | jq -r '.emails[].id'
```

| Command | What it does |
|---|---|
| `accounts`, `folders [account]`, `unread [account]` | Accounts with addresses, folders as `Account:Folder` scopes, unread counts |
| `emails [scope]` / `search [words] --filter F --in scope` | Newest emails in every inbox / search every folder, Gmail-style filters, `--page`, `--order` |
| `read <id>`, `thread <id>` | One email, or the whole conversation, with a `message://` link that opens it in Apple Mail |
| `attachment <id> [n]` | List; `--text`, `--save [--dir D]`, `--stream` |
| `save-folders` | Where `--save` may write and where `draft --attach` may take files from: Downloads, plus the folders listed in `~/Library/Application Support/apple-mail-mcp/save-folders.json` |
| `draft`, `move` | Save a new email or a reply unsent in Drafts (same recipient rules as the MCP tools); move one email |
| `senders --in <Account[:Folder]> [--filter F] [--max-rows N]` | Count emails per sender address in one account. Read only, walks date windows past the broker's 500 rows, says PARTIAL and up to which date when it stops at the row budget (0.12.0) |
| `batch propose`, `batch run`, `batch log` | Clean up one inbox: move many emails to Trash or to a folder, mark them read or unread, put a Trash batch back while Trash still holds it. Runs only after the owner presses the button in a window this tool opens (see below) |
| `doctor`, `skill`, `mcp`, `version` | Checks, agent guide, MCP server, version |

Filters: `from:` `to:` `cc:` `subject:` `filename:` `has:attachment` `before:` `after:` `newer_than:` `older_than:` `is:unread` `is:read` `is:flagged`, and bare words (subject, sender or preview). `--json` on any command gives full values, snake_case keys, ISO 8601 dates, and `{"error":{"message":...}}` with a non-zero exit on failure.

**Speed.** Fast search reads Mail's own index: every folder of every account in milliseconds, and account names are cached so Mail need not even be open to search. It comes through XCOM Broker (see below), so the app that runs this tool needs no Full Disk Access. Without the broker, search drives Mail by scripting, sees inboxes only, and refuses the filters it cannot answer honestly. `apple-mail doctor` says which one is in use and why.

## Batches: clean-up the owner confirms in a window

`apple-mail batch` acts on many emails of one account's inbox at once. It exists on the command line only (the MCP server has no batch tool) and only on a Mac where XCOM enforces the mail switches, under its own switch, the channel `mail.apple-batch`.

```sh
apple-mail batch propose trash --account Home --filter "from:shop-news"   # changes nothing; prints a proposal id
apple-mail batch run 3f9a1c0b7d2e          # opens the window; acts only on the button
apple-mail batch propose restore            # put the last Trash batch back in the inbox, while Trash still holds it
apple-mail batch propose trash --account Home --filter "from:shop-news" --max 100   # a smaller batch: the 100 oldest
apple-mail batch log                        # what ran, when, with every email
# A Gmail account (folders under [Gmail]/): propose shows "path": "label"; only emails in Mail's own inbox list can be in the batch
apple-mail batch propose move --account Home --filter "from:shop-news" --to "Shop news" --create   # the folder is made only after the owner's click (0.12.0)
```

- **The yes is the window.** `batch run` opens a window on the Mac with the account, the count, the senders and ten examples. It acts only when the owner presses the action button. Cancel, Return, Escape, two minutes without an answer and a run with no screen are all a no. There is no flag, file or environment variable that stands in for the button. After a no the window is not shown again for ten minutes, and it is shown at most six times an hour.
- **Run checks again.** A proposal lives 15 minutes and runs once. `batch run` selects the emails again with the same rules and refuses when the set differs from the proposal.
- **What a batch may hold.** Mail in the inbox of the one named account, matched by a sender, a subject or a word (never a whole inbox), not flagged (checked again at the moment of the move). Move and mark take any such mail (0.13.1): they are reversible, and the owner's click in the window is the control. Trash keeps the stricter rules: older than 48 hours, not a sign-in, password or verification notice, not from the owner, from a sender the owner has never written to, and the sender's mail must also carry a newsletter marker (`List-Unsubscribe` or `List-Id`), read from the oldest and the newest email of each sender, and the subject must not look like a receipt, an invoice, an order or a booking. Everything else that matched is listed as left alone, with the reason.
- **Whom the owner has written to.** Each Sent folder is asked by itself, by the name the mail index gives it, for mail with the sender's address among its recipients. Every account that is switched on must have a Sent folder this tool can name; if one has none, there is no batch at all and the refusal names the account.
- **This tool erases nothing, but Trash does not keep mail for ever.** Trash is the account's own Trash folder. No command here empties it or deletes from it. The mail service does: Gmail and Google Workspace erase Trash after 30 days, and Mail's own setting "Erase deleted messages" can do the same for any account. `restore` works until then. It takes back only what a logged batch moved there, found by its Message-ID, and puts it in the inbox; labels an email had on Gmail do not come back.
- **Limits.** 500 emails a batch, 20 senders a batch, 2000 emails in 24 hours, one batch at a time.
- **The log.** `~/Library/Application Support/apple-mail-mcp/batches/log.jsonl` (mode 600) holds every confirmed batch: time, account, action, filter, and for each email its number, Message-ID, sender, subject and result.

**What the window protects against, and what it does not.** It stops a model that has only tools, such as an assistant in a chat app with this command behind an MCP server and no shell, file or screen-control tools next to it: such a model cannot press the button. It does not stop a program that may control the screen (macOS Accessibility: a screen-control tool, or a scripting bridge such as `hs -c`), because that program can press the button itself. An agent with a shell on a Mac where such a program runs is in that group; it could also script Mail directly, so the window adds nothing against it. Also: the newsletter marker is checked on two emails per sender, not on every email, and an outsider who can send mail in a sender's name can steer that sample.

## Installation

### 1. One-line install (macOS)

```sh
curl -fsSL https://raw.githubusercontent.com/xcali-labs/macos-mail-mcp/main/install.sh | sh
```

This downloads the latest release for your Mac architecture, verifies its SHA256 checksum, installs `~/.local/bin/apple-mail-mcp`, and links the CLI name `~/.local/bin/apple-mail` to it.

### 2. Claude Desktop / Claude Code

In `~/Library/Application Support/Claude/claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "mail": {
      "command": "/Users/<you>/.local/bin/apple-mail-mcp",
      "args": ["--read-only"]
    },
    "mail-write": {
      "command": "/Users/<you>/.local/bin/apple-mail-mcp",
      "args": ["--write-only"]
    }
  }
}
```

Or with Claude Code:

```sh
claude mcp add mail "$HOME/.local/bin/apple-mail-mcp" --scope user -- --read-only
claude mcp add mail-write "$HOME/.local/bin/apple-mail-mcp" --scope user -- --write-only
```

### 3. Build from source

```sh
make test
make release   # produces dist/apple-mail-mcp-darwin-arm64 and dist/SHA256SUMS (CGO_ENABLED=0)
cp dist/apple-mail-mcp-darwin-arm64 ~/.local/bin/apple-mail-mcp
ln -sf ~/.local/bin/apple-mail-mcp ~/.local/bin/apple-mail
~/.local/bin/apple-mail doctor
~/.local/bin/apple-mail-mcp index-check --deep
~/.local/bin/apple-mail-mcp attachment-check   # kinds, sizes and timings only, never names or text
```

## Tool Reference

Generated via `go run ./cmd/apple-mail-mcp tools-docs`:

| Mode | Name | Params | Description |
|---|---|---|---|
| Read (`--read-only`) | `list_accounts` | none | List account names configured in Mail.app. |
| Read (`--read-only`) | `list_mailboxes` | `account` (string, required) | List mailboxes for an account with unread counts. |
| Read (`--read-only`) | `search_messages` | `account`, `mailbox`, `sender_contains`, `subject_contains`, `unread_only`, `date_from`, `date_to`, `limit`, `scan_limit` | Find emails across accounts and folders. |
| Read (`--read-only`) | `get_message` | `message_id` (required), `include_body` | Get message metadata, a numbered attachment list and optionally full body (cut at 20,000 characters). |
| Read (`--read-only`) | `read_attachment` | `message_id`, `number`, `start` | Read the text of one attachment (PDF, Word, RTF, ODT, HTML, text, CSV, calendar, contact, attached email), 20,000 characters at a time. |
| Read (`--read-only`) | `get_unread_count` | `account` (optional) | Get total and per-mailbox unread counts. |
| Read (`--read-only`) | `get_profile` | none | Read the writing profile, contact profiles and taught preferences. |
| Read (`--read-only`) | `contact_profile` | `contact` (string, required) | Inspect how the user writes to one person (language, greeting, formality, sign-off, addresses) from saved notes and Sent/Inbox history. `addresses` holds only addresses the user has written to; others go in `not_written_to`, and a stranger's email is marked `from_stranger`. |
| Read (`--read-only`) | `sample_sent_mail` | `page` | Read a sample of the user's own words from sent mail. |
| Read (`--read-only`) | `assistant_status` | none | Say why the assistant or email is not working, in plain words, with the one thing to do. |
| Write (`--write-only`) | `create_draft` | `to`, `subject`, `body`, `cc`, `account`, `attachments`, `copy_attachments_from_message_id` | Save a new email unsent in Drafts, to any valid address (the user checks it in Mail before sending), with files from Downloads or copied from another email if asked. An address the user has never written to is saved too, with a warning in the result that names it. |
| Write (`--write-only`) | `reply_draft` | `message_id`, `body`, `attachments`, `copy_attachments_from_message_id` | Save a quoted in-thread reply unsent in Drafts, with files if asked; returns its recipients. With files, a sender the user has never written to is named in a warning. |
| Write (`--write-only`) | `forward_draft` | `message_id`, `to`, `cc`, `body`, `account`, `include_attachments`, `attachments` | Save a forwarded email unsent in Drafts with the original message and its attachments. An address the user has never written to is saved too, with a warning in the result that names it. |
| Write (`--write-only`) | `move_message` | `message_id`, `target_mailbox` | Move one message to another mailbox (trash and junk refused). |
| Write (`--write-only`) | `mark_message` | `message_id`, `read` | Mark one email read or unread. A security notice is never marked read. |
| Write (`--write-only`) | `copy_to_clipboard` | `text` | Copy drafted text to the macOS clipboard; the result holds the copied text. |
| Write (`--write-only`) | `save_attachment` | `message_id`, `number` | Save one attachment in Downloads, never replacing a file, marked as downloaded so macOS checks it before it runs. |
| Write (`--write-only`) | `save_profile` | `profile` | Save the writing profile. |
| Write (`--write-only`) | `save_contact_profile` | `contact`, `profile` | Save a language and tone profile for one contact. An address in it must be one the user has written to. |
| Write (`--write-only`) | `remember` | `preference` | Save one taught preference. |
| Write (`--write-only`) | `forget` | `number` | Delete one taught preference. |

See [FORK.md](FORK.md) for architecture details and [INSTALL-CHECKLIST.md](INSTALL-CHECKLIST.md) for the client installation runbook.

## Fast search through XCOM Broker

XCOM Broker is a separate small program. It can hold the Full Disk Access permission, so this tool does not need it. It answers a few fixed, read-only questions about Mail's search index.

This tool works exactly as before without it. If the broker is not there, nothing changes and nothing slows down.

When the broker is there, a search asks it first, and the broker's answer stands. The search goes on the way it always did (the Mail index directly if this tool can read it, otherwise Mail's scripting) only when the broker could not have said no: it is not running, it says the setup is not enforced, or it says it cannot read Mail's index. A search the broker does not serve (see below) also goes the old way, without asking it.

Two things to know:

- When the broker says no, the search fails with that answer and nothing else is tried: the switch is off in XCOM (`XCOM Broker refused (off)`), the budget is used up (`refused (budget)`, with the seconds to wait), the broker is too slow, answers something odd, or refuses for another reason. A switch or a budget that this tool went around would mean nothing (Security ruling, 15 November 2026).
- **On a Mac where XCOM enforces the switches (`/private/etc/xcom` exists), the switch stops everything (0.8.3).** Every Mail script this tool runs first asks the root-installed `/usr/local/bin/xcom check <channel>` (with an empty environment, from `/`, within 8 seconds since 0.12.0, 2 before). Off means no search, no read, no unread count, no folder list, no draft and no move. Only `--search-engine auto` is allowed there, the mail index is never opened directly (only XCOM Broker reads it), and `index-check` and `attachment-check` are refused. On a Mac without that folder nothing changes. Anything other than a missing folder counts as enforced, so a sandbox that hides `/private/etc/xcom` cannot turn the gate off; this is decided once when the tool starts. What the tool keeps from Mail (the last attachment's text, the account list) is handed out only after the gate says yes again. The assistant's own profile tools (`get_profile`, `save_profile`, `remember`, `forget`) never touch Mail and keep working with the switch off. Not covered: an agent with a shell can still run `osascript` itself; and the CLI checks `mail.apple-cli` while the MCP server checks `mail.apple-mcp`, so a caller who can start the other mode gets the other switch.
- The broker takes only searches with some text in them (a subject, sender, to, cc, file name or word of at least 2 letters or digits) or, without text, a search with one of unread, read, flagged or has-attachment and a start date, when its dates are at most 31 days apart. It takes pages of up to 500 rows in total, and conversations of up to 100 messages. Everything else goes the old way.
- **Files on a draft (0.10.0).** `apple-mail draft ... --attach PATH` (repeatable, also with `--reply-to`) and the `attachments` argument of `create_draft` and `reply_draft` put files on the saved draft. The files must be in Downloads or in a folder the owner of the Mac listed for saving attachments (`save-folders.json`), or inside one: the same rules as `attachment --save`, so hidden folders, Library outside iCloud Drive and the folders the owner of the Mac protected stay closed. At most 10 files, 25 MB in all, no hidden files, links, folders, pipes or empty files, no two with one name. A switch that is off in XCOM stops the draft before any file is opened. After saving, the tool asks Mail what the draft holds and says so, with name and size. If Mail did not keep every file the call fails with a plain sentence and the draft stays in Drafts for the person to fix or delete. Nothing is ever sent.
- **Reading an email (0.9.0).** `read` and `get_message` take the email's text from XCOM Broker when it serves, and from Mail otherwise, so a background job without permission to script Mail can read an email's text. Since 0.10.0 the text is what the person sees: where an email has a plain and an HTML version the HTML is read, text hidden by the sender (hidden elements, `display:none`, zero font size and the like) is left out, links are written with their address, and every part that is not the body is listed as an attachment, named or not. Attachments are still fetched through Mail, and the attachment commands count them as Mail does. So when such an email has attachments, the tool asks Mail for its list (one short script, no text): the numbers shown are always Mail's. When Mail cannot be asked, the attachments are named only, with no number, and the email carries `attachments_incomplete`. What the broker says stands: if it says no, Mail is not asked in its place.
- **Background jobs: `APPLE_MAIL_NO_SCRIPTS` (0.9.0, any value but empty or `0` since 0.10.0).** With this set the tool never drives the Mail app, so macOS never asks about it. Search, thread and read go through XCOM Broker alone. Anything that needs Mail (attachments, drafts, moving, the slow search) fails with a plain error instead.

`apple-mail doctor` has one line, "XCOM Broker:", that says if it is not installed, does not answer, answers but refuses, or works.

Choosing `--search-engine index` or `--search-engine mail` on purpose skips the broker. The broker is not installed until its security review has passed.

## License

MIT (forked from `maximbilan/apple-mail-mcp-go` at `1a843d8`).
