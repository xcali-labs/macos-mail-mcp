# Client Install Checklist

Verify each setting per target Mac; never copy ports or paths blindly from another machine.

## Before the install
- `apple-mail-mcp index-check --deep` passes on the target Mac (0 different, 0 failed).
- `apple-mail-mcp attachment-check` reads attachments on the target Mac (0 failed).
- `apple-mail doctor` shows `Mail index: readable` and `Automation of Mail: allowed` from the app that will run it (`~/.local/bin/apple-mail` links to the same binary).
- The 21 checks in `skill/eval-scenarios.md` pass on a test mailbox.
- Latest macOS security update installed.

## Target Mac settings
- Sleep: raise a 1-minute idle sleep on power so remote maintenance and scheduled runs are not cut off.
- Check free local ports before configuring any local model proxy (`lsof -nP -iTCP:<port> -sTCP:LISTEN`).

## Privatemode proxy (when using a sealed cloud model)
- API key: enter directly in the app, never in a chat.
- Launch at login: ON.
- Start the proxy when the app launches: ON.
- Port: default `8080` if free on the target Mac (or pick a free port and match Jan's base URL).
- HTTPS for browser clients: OFF (not needed for local Jan).
- Reasoning effort: below "max" for responsive chat.
- Upstream, Integration, Models: leave at defaults. Never point at the proxyless API.

## Jan
- Two entries of `~/.local/bin/apple-mail-mcp`, the only active tools: `mail` with `--read-only` and `mail-write` with `--write-only`, both pre-approved (`approvedServers: ["mail", "mail-write"]`) so creating a draft has no extra popup and Apple Mail's Send button is the human check. Details in [FORK.md](FORK.md).
- `toolCallTimeoutSeconds`: `300` (the tool waits up to 4 minutes for a busy Mail; Jan's default of 30 would cut that off).
- Create the "Mail" assistant from `skill/mail-assistant.md`, temperature `0.3`, selected as the default assistant in Jan.
- Model: `glm-5.3` (42/42 on the multilingual eval).
- Fast search comes through XCOM Broker, installed and granted on its own (README, "XCOM Broker"). Jan and every other app that runs the tool stay without that permission.
- Automation of Mail for Jan: click Allow on the target screen at the first call.

## Health check and self-repair
- Write `~/Library/Application Support/apple-mail-mcp/assistant.json` with the user's language, the person they call and the model Jan uses, for example `{"language": "sk", "support": "<first name>", "model": "glm-5.3"}`. The proxy URL is read from the Privatemode app's own settings.
- Run `apple-mail health`: it must print `Cause: ok`.
- Run `apple-mail health --install`: a background job checks at login, every 25 minutes (every 5 while the service is down) and seconds after a failed chat. It tells two failures apart. A stale proxy (Privatemode changed its backend and the app did not re-check it: chat 500, model list fine) is restarted. A Privatemode outage (chat 503, or the app's "Verification failed" because the verify request timed out) is not restarted, except once per 10 minutes to get a stuck app out of "Verification failed"; the user is told it is the service, not their Mac, and told again when it works. It notifies the user in their language only when it fixed a chat they saw failing, or when they must act.
- Support alerts stay off until the receiver is built and Security has reviewed it. Then `support_url` (HTTPS to a public name only; redirects are never followed) and `install_id` (a random id from `uuidgen | tr A-Z a-z`, never a name) in `assistant.json` send only install id, event (down after 30 minutes, recovered, repaired), cause, times and app versions. Failed deliveries back off and are dropped after a day.
- Privatemode Proxy must be installed in `/Applications` (or `~/Applications`) and run from there: the health job finds the app, and the process it restarts, only by that exact path, so a copy run from Downloads or a translocated path is never restarted. Leave `proxy_app` out of `assistant.json`; a value that is not a plain app name stops the health job (the reason is in `~/Library/Logs/apple-mail-mcp/health.log`).
- How causes are read: a timeout or a 5xx on the proxy's verify request is the service (`service_outage`, a TLS handshake timeout included); a certificate or TLS error is the network or the Mac's clock (`secure_connection_blocked`). A failed start older than an hour, dated in the future, or older than the running app is ignored.
- The health job and support alerts never use a proxy from the environment or System Settings: on a network that only allows traffic through a proxy, support alerts cannot be delivered (the user's notifications still work).
- Allow notifications from Script Editor (System Settings > Notifications), or the user never sees the message. Test once with `osascript -e 'display notification "test" with title "Mail assistant"'`.
- Jan's Mail assistant can call `assistant_status` to explain a failure in the chat when the model still answers.

## Current release build

- Tag `v0.13.3` (`make release` produces `dist/apple-mail-mcp-darwin-arm64` and `dist/SHA256SUMS` from a clean checkout).
- Pushing the tag makes GitHub Actions build every asset into a **draft** release (`-trimpath`, Go toolchain pinned in `go.mod`, every action pinned to a commit). Before publishing it, compare the draft's `apple-mail-mcp-darwin-arm64` line in `SHA256SUMS` with the local `make release` hash of the same commit, built in a clean clone that already has the tag (Go stamps the tag into the binary; without it the hash differs): they must be equal. Then publish the draft.
