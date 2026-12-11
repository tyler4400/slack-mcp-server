package handler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
)

func profileFields(user slack.User) []string {
	var fields []string
	for _, field := range []struct{ label, value string }{
		{"Email", user.Profile.Email},
		{"Display Name", user.Profile.DisplayName},
		{"Real Name", cmp.Or(user.RealName, user.Profile.RealName)},
		{"Username", user.Name},
	} {
		if field.value != "" {
			fields = append(fields, field.label+": "+field.value)
		}
	}
	return fields
}

func (ch *ConversationsHandler) SlackReadUserProfile(auth *slack.AuthTestResponse, workspace string) (*mcp.CallToolResult, error) {
	user := ch.apiProvider.ProvideUsersMap().Users[auth.UserID]
	user.Name = cmp.Or(user.Name, auth.User)
	lines := []string{"Organization Name: " + cmp.Or(auth.Team, workspace)}
	lines = append(lines, profileFields(user)...)
	return mcp.NewToolResultJSON(map[string]string{"result": strings.Join(lines, "\n")})
}

func (ch *ConversationsHandler) cardChannelID(ctx context.Context, request mcp.CallToolRequest) (string, error) {
	id := request.GetString("channel_id", "")
	if id == "" {
		return "", errors.New("channel_id is required")
	}
	return ch.resolveChannelID(ctx, id)
}

func cardLimit(request mcp.CallToolRequest, fallback int) (int, error) {
	raw, ok := request.GetArguments()["limit"]
	if !ok {
		return fallback, nil
	}
	n, err := request.RequireInt("limit")
	number, isNumber := raw.(float64)
	if err != nil || n <= 0 || (isNumber && float64(n) != number) {
		return 0, errors.New("limit must be a positive integer")
	}
	return n, nil
}

func cardMessages(messages []Message) string {
	blocks := make([]string, 0, len(messages))
	for _, msg := range messages {
		author := cmp.Or(msg.RealName, msg.UserName, msg.BotName, msg.UserID, "Unknown")
		blocks = append(blocks, fmt.Sprintf("From: %s\nMessage TS: %s\n%s", author, msg.MsgID, msg.Text))
	}
	return strings.Join(blocks, "\n\n")
}

func (ch *ConversationsHandler) cardChannelName(ctx context.Context, id string) string {
	if cached := ch.apiProvider.ProvideChannelsMaps().Channels[id]; strings.Trim(cached.Name, "#@") != "" {
		return strings.TrimPrefix(cached.Name, "#")
	}
	info, err := ch.apiProvider.Slack().GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: id})
	if err != nil || info == nil {
		return ""
	}
	if info.IsIM {
		return ch.getChannelDisplayName(info, "dm", ch.apiProvider.ProvideUsersMap())
	}
	return info.Name
}

func (ch *ConversationsHandler) SlackReadChannel(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := ch.cardChannelID(ctx, request)
	if err != nil {
		return nil, err
	}
	limit, err := cardLimit(request, defaultConversationsNumericLimit)
	if err != nil {
		return nil, err
	}
	name := ch.cardChannelName(ctx, id)
	header := fmt.Sprintf("Channel: %s (%s)", cmp.Or(name, id), id)
	history, err := ch.apiProvider.Slack().GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{ChannelID: id, Limit: limit})
	if err != nil {
		if name == "" {
			return nil, err
		}
		// The card can still label the destination when history is unavailable.
		return mcp.NewToolResultJSON(map[string]string{"messages": header, "warning": err.Error()})
	}
	messages := ch.convertMessagesFromHistory(ctx, history.Messages, id, true)
	body := cardMessages(messages)
	if body != "" {
		header += "\n\n" + body
	}
	return mcp.NewToolResultJSON(map[string]string{"messages": header})
}

func (ch *ConversationsHandler) SlackReadThread(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := ch.cardChannelID(ctx, request)
	if err != nil {
		return nil, err
	}
	ts := request.GetString("message_ts", "")
	if ts == "" {
		return nil, errors.New("message_ts is required")
	}
	limit, err := cardLimit(request, defaultConversationsNumericLimit)
	if err != nil {
		return nil, err
	}
	replies, _, _, err := ch.apiProvider.Slack().GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{
		ChannelID: id, Timestamp: ts, Limit: limit,
	})
	if err != nil {
		return nil, err
	}
	// conversations.replies returns the parent first. Keep message subtypes so
	// a file share or broadcast parent is also available for the preview.
	messages := ch.convertMessagesFromHistory(ctx, replies, id, true)
	if len(messages) == 0 || messages[0].MsgID != ts {
		return nil, errors.New("Slack did not return the requested thread parent")
	}
	return mcp.NewToolResultJSON(map[string]string{"messages": cardMessages(messages)})
}

var conversationID = regexp.MustCompile("^[CDG][A-Z0-9]+$")

func (ch *ConversationsHandler) SlackSendMessage(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	channel, err := ch.cardChannelID(ctx, request)
	if err != nil {
		return nil, err
	}
	// Compare policies against conversation IDs. Slack can also accept a
	// user ID as a posting destination and open a DM with a different ID.
	if !conversationID.MatchString(channel) {
		return nil, errors.New("channel_id must identify a Slack channel or DM")
	}
	request.Params.Arguments = map[string]any{
		"channel_id": channel,
		"text":       request.GetString("message", ""),
		"thread_ts":  request.GetString("thread_ts", ""),
	}
	return ch.ConversationsAddMessageHandler(ctx, request)
}

func (ch *ConversationsHandler) SlackListChannelMembers(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := ch.cardChannelID(ctx, request)
	if err != nil {
		return nil, err
	}
	users := ch.apiProvider.ProvideUsersMap().Users
	var blocks []string
	params := &slack.GetUsersInConversationParameters{ChannelID: id, Limit: 200}
	for {
		members, next, err := ch.apiProvider.Slack().GetUsersInConversationContext(ctx, params)
		if err != nil {
			return nil, err
		}
		for _, member := range members {
			lines := []string{fmt.Sprintf("## Member %d", len(blocks)+1), "ID: " + member}
			lines = append(lines, profileFields(users[member])...)
			blocks = append(blocks, strings.Join(lines, "\n"))
		}
		if next == "" {
			break
		}
		params.Cursor = next
	}
	return mcp.NewToolResultJSON(map[string]string{"members": strings.Join(blocks, "\n\n")})
}

func (ch *ChannelsHandler) SlackListUserChannels(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	limit, err := cardLimit(request, 100)
	if err != nil {
		return nil, err
	}
	types := request.GetString("types", "")
	if types == "" {
		types = strings.Join(request.GetStringSlice("types", nil), ",")
	}
	channels, err := ch.listUserChannels(ctx, types, "", limit)
	if err != nil {
		return nil, err
	}
	var blocks []string
	for _, channel := range channels {
		blocks = append(blocks, fmt.Sprintf("## %s\n- **ID:** %s\n- **Name:** %s", channel.Name, channel.ID, channel.Name))
	}
	return mcp.NewToolResultJSON(map[string]string{"result": strings.Join(blocks, "\n\n")})
}
