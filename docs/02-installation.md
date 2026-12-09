### 2. Installation

Choose one of these installation methods for this fork:

- [macOS Shared LaunchAgent](04-macos-launchagent.md) — recommended on macOS when sharing one server across multiple MCP clients (`scripts/macos/install.sh`)
- **Standalone binary (any OS)** — download a prebuilt binary from [GitHub Releases](https://github.com/tyler4400/slack-mcp-server/releases) or build from source with `go build ./cmd/slack-mcp-server`, then run it directly with `--transport stdio|http|sse`

Upstream-only methods (pull upstream `korotovsky/slack-mcp-server` and do not include this fork's drafts tools or HTTP guard):

- [DXT Extension](03-configuration-and-usage.md#Using-DXT)
- [Cursor Installer](03-configuration-and-usage.md#Using-Cursor-Installer)
- [npx](03-configuration-and-usage.md#Using-npx)
- [Docker](03-configuration-and-usage.md#Using-Docker)

See next: [Configuration and Usage](03-configuration-and-usage.md)
