package handler

import (
	"context"
	"strings"

	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/slack-go/slack"
)

// mentionResolver maps a bare "@name" in draft text to a rich_text mention
// element, or returns nil when the name is unknown or ambiguous.
type mentionResolver func(name string) map[string]any

var broadcastRanges = map[string]bool{"here": true, "channel": true, "everyone": true}

// mentionFromName handles the names every workspace understands (@here,
// @channel, @everyone) and defers the rest to resolve.
func mentionFromName(name string, resolve mentionResolver) map[string]any {
	if lower := strings.ToLower(name); broadcastRanges[lower] {
		return map[string]any{"type": "broadcast", "range": lower}
	}
	if resolve == nil {
		return nil
	}
	return resolve(name)
}

// isMentionBoundary reports whether "@" at this position starts a mention
// rather than sitting inside a word such as an e-mail address.
func isMentionBoundary(line string, at int) bool {
	if at == 0 {
		return true
	}
	prev := line[at-1]
	isWordByte := prev >= 'a' && prev <= 'z' || prev >= 'A' && prev <= 'Z' || prev >= '0' && prev <= '9'
	return !isWordByte && !strings.ContainsRune("._-/+", rune(prev))
}

// draftMentionResolver resolves "@name" against the cached users (username,
// then display name) and, failing that, the workspace's user group handles.
func (ch *ConversationsHandler) draftMentionResolver(ctx context.Context) mentionResolver {
	users := ch.apiProvider.ProvideUsersMap()
	var groups []slack.UserGroup
	groupsLoaded := false
	return func(name string) map[string]any {
		if userID := lookupUserByName(users, name); userID != "" {
			return map[string]any{"type": "user", "user_id": userID}
		}
		if !groupsLoaded {
			groupsLoaded = true
			groups, _ = ch.apiProvider.Slack().GetUserGroupsContext(ctx)
		}
		for _, group := range groups {
			if group.DateDelete == 0 && strings.EqualFold(group.Handle, name) {
				return map[string]any{"type": "usergroup", "usergroup_id": group.ID}
			}
		}
		return nil
	}
}

// lookupUserByName returns the ID of the one active user whose username or
// display name equals name (case-insensitive), or "" when none or several match.
func lookupUserByName(users *provider.UsersCache, name string) string {
	if users == nil {
		return ""
	}
	if id, ok := users.UsersInv[name]; ok {
		return id
	}
	match := ""
	for id, user := range users.Users {
		if user.Deleted {
			continue
		}
		if strings.EqualFold(user.Name, name) ||
			strings.EqualFold(user.Profile.DisplayName, name) ||
			strings.EqualFold(user.Profile.DisplayNameNormalized, name) {
			if match != "" && match != id {
				return ""
			}
			match = id
		}
	}
	return match
}
