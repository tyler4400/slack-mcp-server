package provider_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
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

const localDraftTools = "conversations_history,conversations_replies,conversations_search_messages,conversations_unreads,channels_list,users_search,usergroups_list,saved_list,attachment_get_data,drafts_create,drafts_list,drafts_delete"
const approvalCardTools = "slack_read_user_profile,slack_read_channel,slack_read_thread,slack_send_message,slack_list_channel_members,slack_list_user_channels"
const enabledTools = localDraftTools + ",conversations_add_message," + approvalCardTools
const parentTS = "1700000000.000001"

type cardSlack struct {
	provider.SlackAPI
	auth       slack.AuthTestResponse
	history    slack.GetConversationHistoryParameters
	historyErr error
	replies    slack.GetConversationRepliesParameters
	types      []string
	posts      []string
}

func (s *cardSlack) AuthTest() (*slack.AuthTestResponse, error) { return &s.auth, nil }

func (s *cardSlack) GetConversationInfoContext(_ context.Context, params *slack.GetConversationInfoInput) (*slack.Channel, error) {
	info := &slack.Channel{}
	info.ID, info.Name = params.ChannelID, "general"
	return info, nil
}

func (s *cardSlack) GetConversationHistoryContext(_ context.Context, params *slack.GetConversationHistoryParameters) (*slack.GetConversationHistoryResponse, error) {
	s.history = *params
	return &slack.GetConversationHistoryResponse{}, s.historyErr
}

func (s *cardSlack) GetConversationRepliesContext(_ context.Context, params *slack.GetConversationRepliesParameters) ([]slack.Message, bool, string, error) {
	s.replies = *params
	return []slack.Message{
		{Msg: slack.Msg{User: "U2", Timestamp: parentTS, SubType: "file_share", Text: "Parent \"body\"\nsecond line"}},
		{Msg: slack.Msg{User: "U2", Timestamp: "1700000001.000001", Text: "A reply"}},
	}, false, "", nil
}

func (s *cardSlack) GetUsersInConversationContext(_ context.Context, params *slack.GetUsersInConversationParameters) ([]string, string, error) {
	if params.Cursor == "" {
		return []string{"U1"}, "second", nil
	}
	return []string{"U2"}, "", nil
}

func (s *cardSlack) GetConversationsForUserContext(_ context.Context, params *slack.GetConversationsForUserParameters) ([]slack.Channel, string, error) {
	s.types = params.Types
	var dm slack.Channel
	dm.ID, dm.IsIM, dm.User = "D1", true, "U2"
	return []slack.Channel{dm}, "", nil
}

func (s *cardSlack) PostMessageContext(_ context.Context, channel string, _ ...slack.MsgOption) (string, string, error) {
	s.posts = append(s.posts, channel)
	return channel, "1700000002.000001", nil
}

// Loop HTTP requests straight back into the MCP handler without opening a socket.
type cardTransport struct{ http.Handler }

func (tr cardTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	tr.ServeHTTP(w, req)
	return w.Result(), nil
}

func cardClient(t *testing.T, enabled string, api *cardSlack) *client.Client {
	t.Helper()
	t.Setenv("SLACK_MCP_ENABLED_TOOLS", enabled)
	t.Setenv("SLACK_MCP_API_KEY", "")
	t.Setenv("SLACK_MCP_SSE_API_KEY", "")
	t.Setenv("SLACK_MCP_ADD_MESSAGE_MARK", "")
	p := provider.NewFixtureProvider(api, &provider.UsersCache{Users: map[string]slack.User{
		"U2": {Name: "alex", RealName: "Alex Li", Profile: slack.UserProfile{DisplayName: "Alex", Email: "alex@example.test"}},
	}}, &provider.ChannelsCache{
		Channels:    map[string]provider.Channel{"C2": {ID: "C2", Name: "#blocked"}},
		ChannelsInv: map[string]string{"#blocked": "C2"},
	})
	var names []string
	if enabled != "" {
		names = strings.Split(enabled, ",")
	}
	srv := server.NewMCPServer(p, zap.NewNop(), names).ServeHTTP("", "localhost")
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

func callCard(t *testing.T, c *client.Client, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	var req mcp.CallToolRequest
	req.Params.Name, req.Params.Arguments = tool, args
	result, err := c.CallTool(t.Context(), req)
	require.NoError(t, err)
	require.Len(t, result.Content, 1)
	return result
}

func cardField(t *testing.T, result *mcp.CallToolResult, key string) string {
	t.Helper()
	require.False(t, result.IsError, "%v", result.Content)
	var decoded map[string]string
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(mcp.TextContent).Text), &decoded))
	require.Contains(t, decoded, key)
	structured, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	require.JSONEq(t, result.Content[0].(mcp.TextContent).Text, string(structured))
	return decoded[key]
}

func TestUnitApprovalCardToolRegistration(t *testing.T) {
	const switchName = "SLACK_MCP_APPROVAL_CARD_TOOLS"
	t.Setenv(switchName, "") // Restore the caller's environment after testing the unset case.
	require.NoError(t, os.Unsetenv(switchName))
	all := strings.Split(approvalCardTools, ",")
	for _, tc := range []struct {
		name, enabled, switchValue string
		want                       []string
	}{
		{"default", "", "", nil},
		{"draft and read tools", localDraftTools, "", nil},
		{"local setup with sending", localDraftTools + ",conversations_add_message", "", nil},
		{"explicit approval card tools", approvalCardTools, "", all},
		{"switch with empty list", "", "true", all},
		{"any nonempty switch with empty list", "", "false", all},
		{"explicit list overrides switch", localDraftTools, "true", nil},
		{"only listed alias is visible", "slack_send_message", "true", []string{"slack_send_message"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.switchValue != "" {
				t.Setenv(switchName, tc.switchValue)
			}
			api := &cardSlack{auth: slack.AuthTestResponse{URL: "https://acme.slack.com/"}}
			c := cardClient(t, tc.enabled, api)
			list, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
			require.NoError(t, err)
			var got []string
			for _, tool := range list.Tools {
				if strings.HasPrefix(tool.Name, "slack_") {
					got = append(got, tool.Name)
				}
			}
			require.ElementsMatch(t, tc.want, got)
		})
	}
}

func TestUnitApprovalCardDiscoveryAndReads(t *testing.T) {
	api := &cardSlack{auth: slack.AuthTestResponse{URL: "https://acme.slack.com/", Team: "ACME & Co", User: "reviewer", UserID: "U1"}}
	c := cardClient(t, enabledTools, api)
	list, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	names := map[string]mcp.Tool{}
	for _, tool := range list.Tools {
		names[tool.Name] = tool
	}
	for _, name := range strings.Split(enabledTools, ",") {
		require.Contains(t, names, name)
	}
	require.Empty(t, names["slack_read_user_profile"].InputSchema.Required)
	for _, tool := range []string{"slack_read_channel", "slack_read_thread"} {
		for _, param := range []string{"limit", "response_format"} {
			property := names[tool].InputSchema.Properties[param].(map[string]any)
			require.ElementsMatch(t, []string{"string", "number"}, property["type"])
		}
	}

	profile := callCard(t, c, "slack_read_user_profile", map[string]any{})
	require.Equal(t, "Organization Name: ACME & Co\nUsername: reviewer", cardField(t, profile, "result"))
	for _, tc := range []struct{ limit, format any }{{2, "text"}, {"2", 1}} {
		args := map[string]any{"channel_id": "C1", "limit": tc.limit, "response_format": tc.format}
		require.Equal(t, "Channel: general (C1)", cardField(t, callCard(t, c, "slack_read_channel", args), "messages"))
		require.Equal(t, "C1", api.history.ChannelID)
		require.Equal(t, 2, api.history.Limit)

		args["message_ts"] = parentTS
		thread := cardField(t, callCard(t, c, "slack_read_thread", args), "messages")
		require.Equal(t, "From: Alex Li\nMessage TS: "+parentTS+"\nParent \"body\"\nsecond line\n\nFrom: Alex Li\nMessage TS: 1700000001.000001\nA reply", thread)
		require.Equal(t, "C1", api.replies.ChannelID)
		require.Equal(t, parentTS, api.replies.Timestamp)
		require.Equal(t, 2, api.replies.Limit)
	}
	api.historyErr = errors.New("missing_scope")
	require.Equal(t, "Channel: blocked (C2)", cardField(t, callCard(t, c, "slack_read_channel", map[string]any{"channel_id": "C2"}), "messages"))

	members := cardField(t, callCard(t, c, "slack_list_channel_members", map[string]any{"channel_id": "D1", "response_format": "text"}), "members")
	require.Equal(t, "## Member 1\nID: U1\n\n## Member 2\nID: U2\nEmail: alex@example.test\nDisplay Name: Alex\nReal Name: Alex Li\nUsername: alex", members)
	for _, types := range []any{"im", []string{"im"}} {
		dms := cardField(t, callCard(t, c, "slack_list_user_channels", map[string]any{"types": types, "limit": "1"}), "result")
		require.Contains(t, dms, "- **ID:** D1\n- **Name:** @alex")
		require.Equal(t, []string{"im"}, api.types)
	}
	require.Empty(t, api.posts)
}

func TestUnitApprovalCardProfileWithCachedUser(t *testing.T) {
	api := &cardSlack{auth: slack.AuthTestResponse{URL: "https://acme.slack.com/", UserID: "U2"}}
	c := cardClient(t, enabledTools, api)
	profile := callCard(t, c, "slack_read_user_profile", map[string]any{})
	require.Equal(t, "Organization Name: acme\nEmail: alex@example.test\nDisplay Name: Alex\nReal Name: Alex Li\nUsername: alex", cardField(t, profile, "result"))
}

func TestUnitApprovalCardSendPolicy(t *testing.T) {
	t.Setenv("SLACK_MCP_APPROVAL_CARD_TOOLS", "true")
	t.Run("default disables sending", func(t *testing.T) {
		t.Setenv("SLACK_MCP_APPROVAL_CARD_TOOLS", "")
		t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "")
		api := &cardSlack{auth: slack.AuthTestResponse{URL: "https://acme.slack.com/"}}
		c := cardClient(t, "", api)
		var req mcp.CallToolRequest
		req.Params.Name = "slack_send_message"
		req.Params.Arguments = map[string]any{"channel_id": "C1", "message": "approved"}
		_, err := c.CallTool(t.Context(), req)
		require.ErrorContains(t, err, "tool 'slack_send_message' not found")
		require.Empty(t, api.posts)
	})

	for _, tc := range []struct{ name, enabled, policy, destination, wantError string }{
		{"card switch alone cannot enable sending", "", "", "C1", "sending is disabled: conversations_add_message is not enabled"},
		{"allowlist rejects resolved ID", enabledTools, "C1", "#blocked", "not allowed"},
		{"denylist rejects resolved ID", enabledTools, "!C2", "#blocked", "not allowed"},
		{"DM policy cannot be bypassed with a user ID", enabledTools, "!D1", "U2", "channel_id"},
		{"disabled switch rejects valid channel", enabledTools, "false", "C1", "not allowed"},
		{"alias alone cannot enable sending", "slack_send_message", "true", "C1", "sending is disabled: conversations_add_message is not enabled"},
		{"allowlist permits approved thread reply", enabledTools, "C1", "C1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", tc.policy)
			api := &cardSlack{auth: slack.AuthTestResponse{URL: "https://acme.slack.com/", Team: "ACME"}}
			c := cardClient(t, tc.enabled, api)
			r := callCard(t, c, "slack_send_message", map[string]any{"channel_id": tc.destination, "message": "approved", "thread_ts": parentTS})
			output := r.Content[0].(mcp.TextContent).Text
			if tc.wantError != "" {
				require.True(t, r.IsError, "%s", output)
				require.Contains(t, output, tc.wantError)
				require.Empty(t, api.posts)
				return
			}
			require.False(t, r.IsError, "%s", output)
			require.Contains(t, output, "in thread "+parentTS)
			require.Equal(t, []string{"C1"}, api.posts)
		})
	}
}
