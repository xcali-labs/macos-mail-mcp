# Changelog

## 0.13.2

Changes since 0.3.1, the last public release.

### Drafts: who a draft may go to

- **The MCP tools warn, they do not refuse.** `create_draft` and `forward_draft` save an unsent draft to any valid address, a new one included. When an address is one the user has never written to (not their own, not in `allowed-recipients.txt`, not a recipient of their sent mail), the draft is still saved and the result carries a `warning` that names it; the `status` starts with that warning too. An address that could not be checked is named as unchecked, to be treated as new. Nothing is ever sent: the user reads the draft in Apple Mail and presses Send. (0.13.0 dropped this warning together with the old refusal; 0.13.2 brings the warning back.)
- The command line `apple-mail draft` keeps the older rule: the user's own addresses, people found in Sent folders, or addresses listed in `~/Library/Application Support/apple-mail-mcp/allowed-recipients.txt`. A check that could not be made is reported as such, never as a "no" (0.10.0).
- `reply_draft` still answers the sender only, never all, and warns when a `Reply-To` points somewhere else.

### Save folders: protected folders are the owner's

- The folders that stay closed to saving and attaching, whatever the save list says, are built in for hidden folders and `~/Library` outside iCloud Drive. More can be added only by root, in `/private/etc/apple-mail-mcp/protected-folders.json`: `{"version":1,"trees":[{"tree":"Work","open":["Work/downloads"]}]}`, folders relative to the home folder, each with the few folders inside it a list may still open. A missing file adds nothing. A file that is damaged, is a link, or is not owned by root alone (or sits in a folder that is not) closes every folder: nothing is saved or attached until root fixes it, and `save-folders` and `doctor` say so.

### New tools

- `forward_draft`: forward an email with its attachments, saved unsent in Drafts (0.13.0).
- `contact_profile` and `save_contact_profile`: how the user writes to one person (language, greeting, formality, sign-off), from saved notes and 1-on-1 sent mail; greeting and sign-off lines are filtered, and people who share a first name are told apart by their saved addresses (0.13.0).
- `mark_message` (read or unread) and `copy_to_clipboard` (0.13.0).
- `read_attachment` and `save_attachment`: read the text of an attachment, or save it into Downloads or a folder the owner listed, never replacing a file, marked as downloaded (0.4.0, 0.6.1, 0.7.0).
- `assistant_status`: says in plain words why the assistant or email is not working (0.6.0, 0.8.4).
- `search_messages` gains `to_contains` and `words` (0.13.0).
- Files on a draft: `attachments` on `create_draft` and `reply_draft`, from the save folders only (0.10.0).

### Command line

- The binary is also `apple-mail`, a command-line tool for people and for agents with a shell: `doctor`, `search` with Gmail-style filters, `read`, `thread`, `emails`, `accounts`, `attachment`, `draft`, `senders`, `save-folders` (0.5.0 onward).
- `apple-mail batch`: trash, move, mark and restore many emails of one inbox, only after the owner clicks the action button in a window the tool opens itself (0.11.0). From 0.13.1 move and mark take any unflagged inbox mail; Trash keeps its stricter rules (older than 48 hours, never written to, a newsletter marker, no receipts or security notices). Gmail label paths and a new folder made only after the click (0.12.0).

### Reading and safety

- Fast search and reading through XCOM Broker, a separate program, so this tool itself needs no extra macOS permission to search fast (0.8.0, 0.9.0). On a Mac where XCOM enforces the mail switches, a switch that is off stops every Mail script (0.8.3).
- What the agent reads is what the person sees: HTML mail is read with an HTML5 parser, and text Mail would not show (hidden, tiny, off-screen, same colour as the background) is not given to the agent (0.10.0).
- Every text the command line prints goes through one terminal-safe filter (0.8.1).
- A health job checks the assistant at login and on a timer, and can restart a stalled proxy (0.6.0 onward).
- Mail that is busy syncing is waited for, up to 4 minutes, before a call fails.

### Compatibility

- Go 1.26 or later. macOS on Apple silicon for the release binary.
