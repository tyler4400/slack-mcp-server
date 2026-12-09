# macOS: one shared server as a LaunchAgent

Started over stdio, every MCP client session launches its own copy of the
server (through `npx`, three processes each). With several agents open that
adds up to dozens of copies. On macOS you can instead run **one** server as a
per-user LaunchAgent, serving every client over HTTP on `127.0.0.1`:

- started at login and restarted by launchd if it exits;
- the Slack session (`xoxc` token + `d` cookie) and the API key live in the
  login keychain, not in any client's config file;
- a desktop notification tells you when Slack rejects the session;
- one users/channels cache, shared by all clients.

## Install

Clone the repository and run `scripts/macos/install.sh` (needs Go to build from the checkout; or download a prebuilt macOS binary from [GitHub Releases](https://github.com/tyler4400/slack-mcp-server/releases) and pass its path as the argument, no Go needed):

```bash
# Build from this checkout:
scripts/macos/install.sh
# Or install a prebuilt release binary without Go:
# scripts/macos/install.sh ~/Downloads/slack-mcp-server-darwin-arm64

~/.local/bin/slack-mcp-token-update
```

Add `~/.local/bin` to your `PATH` (e.g. `export PATH="$HOME/.local/bin:$PATH"` in `~/.zshrc`) if you want to run `slack-mcp-token-update` without a path prefix.

`install.sh` sets up **one** background service (`local.slack-mcp-server`), not multiple daemons. It places four files into `~/.local/bin`: the `slack-mcp-server` binary plus three helper scripts (`slack-mcp-run` as the LaunchAgent entry point, `slack-mcp-token-update` to save/check tokens, and `slack-mcp-auth-alert` for expiry notifications).
It also writes `~/.config/slack-mcp-server/env` (settings without secrets; an
existing file is kept), generates an API key in the keychain and writes
`~/Library/LaunchAgents/local.slack-mcp-server.plist`. The service starts once
a session is stored. Run `install.sh` again after pulling changes (or with a newer release binary): it replaces the binary and helper scripts and restarts the service, while preserving your existing `~/.config/slack-mcp-server/env`.

| Item | Location |
|---|---|
| Settings | `~/.config/slack-mcp-server/env` (host, port, enabled tools, draft allowlist) |
| Secrets | login keychain, service `slack-mcp-server`, accounts `xoxc`, `xoxd`, `api-key` |
| Log | `~/Library/Logs/slack-mcp-server.log`: warnings and errors by default for new env files (existing env files keep their previous `SLACK_MCP_LOG_LEVEL`; `info` also logs each tool call) |
| Endpoint | `http://127.0.0.1:13080/mcp`, header `Authorization: Bearer <api-key>` |

The default `SLACK_MCP_ENABLED_TOOLS` in the env file exposes the read-only
tools and the drafts tools only: nothing can post, react, change user groups
(`usergroups_me` can join and leave, so it is left out), join, leave or mark
channels read. `drafts_create` cannot upload local files unless you set
`SLACK_MCP_DRAFTS_FILE_UPLOAD=true`.

Over HTTP every request needs the API key, `initialize` and `tools/list`
included, and while the server listens on a loopback address it rejects
requests whose `Host` header is not loopback (protection against DNS
rebinding from a web page).

## Store or refresh the Slack session

`slack-mcp-token-update` asks for both values (input hidden), checks them with
`auth.test` before saving anything, stores them in the keychain and restarts
the service. `slack-mcp-token-update --check` tests the stored session and that the service process, not some other program, is listening on the port.

To get the values from web Slack in Chrome:

1. Open <https://app.slack.com> and sign in to the workspace.
2. Open DevTools (Option-Command-I) > **Console** and run
   `Object.values(JSON.parse(localStorage.localConfig_v2).teams).map(t => [t.name, t.token])`.
   Copy the `xoxc-…` value of your workspace. Chrome may first ask you to type
   `allow pasting`.
3. DevTools > **Application** > Storage > **Cookies** > `https://app.slack.com`:
   copy the value of the cookie named `d` (it starts with `xoxd-`). It is
   HttpOnly, so the Console cannot read it.

If you copied the cookie with DevTools' "Show URL-decoded" on, the script
encodes it back. Signing out of Slack in that browser ends the session;
refresh it the same way.

When Slack rejects the session (`invalid_auth` and similar), the server runs
`SLACK_MCP_AUTH_ALERT_COMMAND`; the installed `slack-mcp-auth-alert` shows a
macOS notification at most once an hour.

## Point the clients at it

Read the API key with
`security find-generic-password -s slack-mcp-server -a api-key -w`.

Claude Code:

```bash
claude mcp add --scope user --transport http slack http://127.0.0.1:13080/mcp \
  --header "Authorization: Bearer <api-key>"
```

Codex (`~/.codex/config.toml`); export `SLACK_MCP_API_KEY` in the environment
Codex starts from, or use `http_headers` instead:

```toml
[mcp_servers.slack]
url = "http://127.0.0.1:13080/mcp"
bearer_token_env_var = "SLACK_MCP_API_KEY"
```

Cursor (`~/.cursor/mcp.json`):

```json
{ "mcpServers": { "slack": {
  "url": "http://127.0.0.1:13080/mcp",
  "headers": { "Authorization": "Bearer <api-key>" }
} } }
```

Google Antigravity:

```bash
agy mcp add -H "Authorization: Bearer <api-key>" slack http://127.0.0.1:13080/mcp
```

## Operate

```bash
launchctl print gui/$(id -u)/local.slack-mcp-server     # state, PID, last exit
launchctl kickstart -k gui/$(id -u)/local.slack-mcp-server  # restart
launchctl bootout gui/$(id -u)/local.slack-mcp-server    # stop until next login
tail -f ~/Library/Logs/slack-mcp-server.log
```
