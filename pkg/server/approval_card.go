package server

import (
	"context"
	"errors"

	"github.com/korotovsky/slack-mcp-server/pkg/handler"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/slack-go/slack"
)

func registerApprovalCardTools(s *server.MCPServer, conversations *handler.ConversationsHandler, channels *handler.ChannelsHandler, auth *slack.AuthTestResponse, workspace string, enabledTools []string, sendEnabled bool) {
	readOnly := mcp.WithReadOnlyHintAnnotation(true)
	channel := mcp.WithString("channel_id", mcp.Required(), mcp.Description("Slack channel or DM ID."))
	stringOrNumber := func(schema map[string]any) { schema["type"] = []string{"string", "number"} }
	limit := mcp.WithAny("limit", stringOrNumber, mcp.Description("Maximum number of items. Accepts a number or numeric string."))
	format := mcp.WithAny("response_format", stringOrNumber, mcp.Description("Accepted for compatibility. Results use the approval card's text format inside JSON."))

	if shouldAddTool(ToolSlackReadUserProfile, enabledTools, "SLACK_MCP_APPROVAL_CARD_TOOLS") {
		s.AddTool(mcp.NewTool(ToolSlackReadUserProfile, readOnly,
			mcp.WithDescription("Read the authenticated user's workspace and available profile fields."),
		), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return conversations.SlackReadUserProfile(auth, workspace)
		})
	}

	if shouldAddTool(ToolSlackReadChannel, enabledTools, "SLACK_MCP_APPROVAL_CARD_TOOLS") {
		s.AddTool(mcp.NewTool(ToolSlackReadChannel, readOnly, channel, limit, format,
			mcp.WithDescription("Read the channel name and recent messages."),
		), conversations.SlackReadChannel)
	}

	if shouldAddTool(ToolSlackReadThread, enabledTools, "SLACK_MCP_APPROVAL_CARD_TOOLS") {
		s.AddTool(mcp.NewTool(ToolSlackReadThread, readOnly, channel, limit, format,
			mcp.WithString("message_ts", mcp.Required(), mcp.Description("Parent message timestamp.")),
			mcp.WithDescription("Read the parent message and replies in a Slack thread."),
		), conversations.SlackReadThread)
	}

	if shouldAddTool(ToolSlackSendMessage, enabledTools, "SLACK_MCP_APPROVAL_CARD_TOOLS") {
		s.AddTool(mcp.NewTool(ToolSlackSendMessage, channel, mcp.WithDestructiveHintAnnotation(true),
			mcp.WithString("message", mcp.Required(), mcp.Description("Approved message text.")),
			mcp.WithString("thread_ts", mcp.Description("Parent timestamp for a thread reply.")),
			mcp.WithDescription("Send an approved message using the conversations_add_message policy."),
		), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if !sendEnabled {
				return nil, errors.New("sending is disabled: conversations_add_message is not enabled")
			}
			return conversations.SlackSendMessage(ctx, req)
		})
	}

	if shouldAddTool(ToolSlackListChannelMembers, enabledTools, "SLACK_MCP_APPROVAL_CARD_TOOLS") {
		s.AddTool(mcp.NewTool(ToolSlackListChannelMembers, readOnly, channel, format,
			mcp.WithDescription("List conversation members and available profile fields."),
		), conversations.SlackListChannelMembers)
	}

	if shouldAddTool(ToolSlackListUserChannels, enabledTools, "SLACK_MCP_APPROVAL_CARD_TOOLS") {
		s.AddTool(mcp.NewTool(ToolSlackListUserChannels, readOnly, limit,
			mcp.WithAny("types", func(schema map[string]any) {
				schema["type"] = []string{"string", "array"}
				schema["items"] = map[string]string{"type": "string"}
			}, mcp.Description("Conversation types as a comma-separated string or array, e.g. im.")),
			mcp.WithDescription("List conversations the authenticated user belongs to."),
		), channels.SlackListUserChannels)
	}
}
