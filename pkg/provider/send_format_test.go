package provider_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/korotovsky/slack-mcp-server/pkg/server"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type capturePostSlack struct {
	cardSlack
	captured []capturedPost
}

type capturedPost struct {
	channel string
	values  url.Values
}

func (s *capturePostSlack) PostMessageContext(_ context.Context, channel string, options ...slack.MsgOption) (string, string, error) {
	_, values, err := slack.UnsafeApplyMsgOptions("", channel, "", options...)
	if err != nil {
		return "", "", err
	}
	s.captured = append(s.captured, capturedPost{channel: channel, values: values})
	return channel, "1700000002.000001", nil
}

func captureClient(t *testing.T, api provider.SlackAPI) *client.Client {
	t.Helper()
	t.Setenv("SLACK_MCP_ENABLED_TOOLS", enabledTools)
	t.Setenv("SLACK_MCP_API_KEY", "")
	t.Setenv("SLACK_MCP_SSE_API_KEY", "")
	t.Setenv("SLACK_MCP_ADD_MESSAGE_MARK", "")
	p := provider.NewFixtureProvider(api, &provider.UsersCache{Users: map[string]slack.User{}}, &provider.ChannelsCache{
		Channels:    map[string]provider.Channel{"C1": {ID: "C1", Name: "#general"}},
		ChannelsInv: map[string]string{"#general": "C1"},
	})
	srv := server.NewMCPServer(p, zap.NewNop(), strings.Split(enabledTools, ",")).ServeHTTP("", "localhost")
	tr, err := transport.NewStreamableHTTP("http://localhost/mcp", transport.WithHTTPBasicClient(&http.Client{Transport: cardTransport{srv}}))
	require.NoError(t, err)
	c := client.NewClient(tr)
	require.NoError(t, c.Start(t.Context()))
	t.Cleanup(func() { _ = c.Close() })
	var init mcp.InitializeRequest
	init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	_, err = c.Initialize(t.Context(), init)
	require.NoError(t, err)
	return c
}

func TestUnitSendMessageMarkdownCodeFormatting(t *testing.T) {
	t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "C1")

	api := &capturePostSlack{
		cardSlack: cardSlack{auth: slack.AuthTestResponse{URL: "https://acme.slack.com/", Team: "ACME"}},
	}
	c := captureClient(t, api)

	message := strings.Join([]string{
		"请 <@U01234567> 看下：**审批卡测试**",
		"",
		"行内代码：`fmt.Println(\"hi\")`",
		"",
		"- 列表项：[文档](https://example.com)",
		"",
		"```go",
		"package main",
		"func main() {",
		"\tfmt.Println(\"hi\")",
		"}",
		"```",
		"",
		"```json",
		"{\"ok\": true}",
		"```",
	}, "\n")

	res := callCard(t, c, "slack_send_message", map[string]any{
		"channel_id": "C1",
		"message":    message,
		"thread_ts":  parentTS,
	})
	require.False(t, res.IsError, "%v", res.Content)
	require.Len(t, api.captured, 1)

	post := api.captured[0]
	require.Equal(t, "C1", post.channel)
	require.Equal(t, parentTS, post.values.Get("thread_ts"))

	blocksJSON := post.values.Get("blocks")
	require.NotEmpty(t, blocksJSON)
	require.NotContains(t, blocksJSON, "`")

	require.JSONEq(t, `[
		{
			"type": "rich_text",
			"elements": [
				{
					"type": "rich_text_section",
					"elements": [
						{"type": "text", "text": "请 "},
						{"type": "user", "user_id": "U01234567"},
						{"type": "text", "text": " 看下："},
						{"type": "text", "text": "审批卡测试", "style": {"bold": true}}
					]
				}
			]
		},
		{
			"type": "rich_text",
			"elements": [
				{
					"type": "rich_text_section",
					"elements": [
						{"type": "text", "text": "行内代码："},
						{"type": "text", "text": "fmt.Println(\"hi\")", "style": {"code": true}}
					]
				}
			]
		},
		{
			"type": "rich_text",
			"elements": [
				{
					"type": "rich_text_list",
					"style": "bullet",
					"indent": 0,
					"border": 0,
					"offset": 0,
					"elements": [
						{
							"type": "rich_text_section",
							"elements": [
								{"type": "text", "text": "列表项："},
								{"type": "link", "url": "https://example.com", "text": "文档"}
							]
						}
					]
				}
			]
		},
		{
			"type": "rich_text",
			"elements": [
				{
					"type": "rich_text_preformatted",
					"border": 0,
					"language": "go",
					"elements": [
						{"type": "text", "text": "package main\nfunc main() {\n\tfmt.Println(\"hi\")\n}"}
					]
				}
			]
		},
		{
			"type": "rich_text",
			"elements": [
				{
					"type": "rich_text_preformatted",
					"border": 0,
					"language": "json",
					"elements": [
						{"type": "text", "text": "{\"ok\": true}"}
					]
				}
			]
		}
	]`, blocksJSON)
}

func TestUnitConversationsAddMessagePlainTextAndRawBlocksUnchanged(t *testing.T) {
	t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "C1")

	api := &capturePostSlack{
		cardSlack: cardSlack{auth: slack.AuthTestResponse{URL: "https://acme.slack.com/", Team: "ACME"}},
	}
	c := captureClient(t, api)

	t.Run("text/plain disables markdown and does not send blocks", func(t *testing.T) {
		res := callCard(t, c, "conversations_add_message", map[string]any{
			"channel_id":   "C1",
			"payload":      "行内代码：`fmt.Println(\"hi\")`",
			"content_type": "text/plain",
		})
		require.False(t, res.IsError, "%v", res.Content)
		require.Len(t, api.captured, 1)
		require.Empty(t, api.captured[0].values.Get("blocks"))
		require.Equal(t, "行内代码：`fmt.Println(\"hi\")`", api.captured[0].values.Get("text"))
		require.Equal(t, "false", api.captured[0].values.Get("mrkdwn"))
	})

	t.Run("raw blocks pass through directly", func(t *testing.T) {
		res := callCard(t, c, "conversations_add_message", map[string]any{
			"channel_id": "C1",
			"blocks":     `[{"type":"divider"}]`,
		})
		require.False(t, res.IsError, "%v", res.Content)
		require.Len(t, api.captured, 2)
		require.JSONEq(t, `[{"type":"divider"}]`, api.captured[1].values.Get("blocks"))
	})
}
