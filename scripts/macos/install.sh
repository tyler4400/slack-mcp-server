#!/bin/zsh
# Install the server as a per-user LaunchAgent on macOS: one process serving
# every MCP client over HTTP on localhost, started at login and restarted if it
# exits. Run it again after pulling changes to rebuild and restart.
#
#   scripts/macos/install.sh [path/to/slack-mcp-server-binary]
#
# Without an argument the binary is built from this checkout (needs Go).
set -euo pipefail

REPO=${0:A:h:h:h}
BIN_DIR=$HOME/.local/bin
CONF_DIR=$HOME/.config/slack-mcp-server
ENV_FILE=$CONF_DIR/env
LABEL=local.slack-mcp-server
PLIST=$HOME/Library/LaunchAgents/$LABEL.plist
LOG=$HOME/Library/Logs/slack-mcp-server.log
SERVICE=slack-mcp-server

mkdir -p "$BIN_DIR" "$CONF_DIR" "${PLIST:h}"

# 1. Binary
# Build next to the target and move it into place, so a running server's file
# is replaced rather than overwritten.
staged="$BIN_DIR/.slack-mcp-server.new"
if [[ -n ${1:-} ]]; then
  install -m 755 "$1" "$staged"
else
  version=$(git -C "$REPO" describe --tags --always --dirty)
  pkg=github.com/korotovsky/slack-mcp-server/pkg/version
  (cd "$REPO" && CGO_ENABLED=0 go build -o "$staged" \
    -ldflags "-s -w -X '$pkg.Version=$version' -X '$pkg.CommitHash=$(git rev-parse HEAD)' -X '$pkg.BuildTime=$(date -u +%Y-%m-%dT%H:%M:%SZ)' -X '$pkg.BinaryName=slack-mcp-server'" \
    ./cmd/slack-mcp-server)
fi
mv -f "$staged" "$BIN_DIR/slack-mcp-server"
echo "Installed $BIN_DIR/slack-mcp-server"

# 2. Helper scripts
for script in slack-mcp-run slack-mcp-token-update slack-mcp-auth-alert; do
  install -m 755 "$REPO/scripts/macos/$script" "$BIN_DIR/$script"
done

# 3. Settings without secrets (an existing file is kept)
if [[ ! -f $ENV_FILE ]]; then
  cat > "$ENV_FILE" <<'EOF'
# Settings for the Slack MCP LaunchAgent. No secrets here: the session and the
# API key live in the login keychain (service "slack-mcp-server").
SLACK_MCP_HOST=127.0.0.1
SLACK_MCP_PORT=13080
# Tools MCP clients may call: read-only tools plus drafts. Posting, reactions,
# user group changes (usergroups_me can join/leave), joining/leaving channels
# and marking as read stay off.
SLACK_MCP_ENABLED_TOOLS=conversations_history,conversations_replies,conversations_search_messages,conversations_unreads,channels_list,users_search,usergroups_list,saved_list,attachment_get_data,drafts_create,drafts_list,drafts_delete
# Channels drafts_create and drafts_delete may target: true for any, or a
# comma-separated channel ID allowlist.
SLACK_MCP_DRAFTS_TOOL=true
# Let drafts_create upload local files (file_paths). Off: an agent could be
# talked into attaching any readable file.
SLACK_MCP_DRAFTS_FILE_UPLOAD=false
SLACK_MCP_AUTH_ALERT_COMMAND=$HOME/.local/bin/slack-mcp-auth-alert
# info also logs every tool call with its arguments (search terms, channel
# IDs), and the log is never rotated.
SLACK_MCP_LOG_LEVEL=warn
EOF
  echo "Wrote $ENV_FILE"
fi

# 4. API key for the MCP clients (generated once)
if ! security find-generic-password -s "$SERVICE" -a api-key >/dev/null 2>&1; then
  print -r -- "add-generic-password -s $SERVICE -a api-key -w $(openssl rand -hex 24)" | security -i
  echo "Generated an API key in the keychain (service $SERVICE, account api-key)"
fi

# 5. LaunchAgent
cat > "$PLIST" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>$LABEL</string>
  <key>ProgramArguments</key>
  <array><string>$BIN_DIR/slack-mcp-run</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ThrottleInterval</key><integer>60</integer>
  <key>EnvironmentVariables</key>
  <dict><key>PATH</key><string>/usr/bin:/bin:/usr/sbin:/sbin</string></dict>
  <key>StandardOutPath</key><string>$LOG</string>
  <key>StandardErrorPath</key><string>$LOG</string>
</dict>
</plist>
EOF
# The log may record search terms and channel names: keep it private.
touch "$LOG" && chmod 600 "$LOG"

if launchctl bootout "gui/$(id -u)/$LABEL" 2>/dev/null; then
  for _ in {1..10}; do # bootout returns before the job is fully gone
    launchctl print "gui/$(id -u)/$LABEL" >/dev/null 2>&1 || break
    sleep 0.5
  done
fi
if security find-generic-password -s "$SERVICE" -a xoxc >/dev/null 2>&1; then
  launchctl bootstrap "gui/$(id -u)" "$PLIST" || { sleep 2; launchctl bootstrap "gui/$(id -u)" "$PLIST"; }
  echo "Loaded LaunchAgent $LABEL (log: $LOG)"
else
  # Without a session the server would only exit and be restarted every minute.
  echo "Wrote $PLIST. Next: run slack-mcp-token-update; it stores your Slack session and starts the service."
fi
