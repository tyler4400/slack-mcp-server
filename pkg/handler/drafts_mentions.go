package handler

import (
	"context"
	"slices"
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
	return !isWordByte && !strings.ContainsRune("._-/+=?&", rune(prev))
}

// draftMentions resolves "@name" against the cached users and, failing that,
// the workspace's user group handles. groupsErr is set when the user groups
// could not be loaded, and ambiguous lists names several users answer to, so
// callers can tell "unknown" from "lookup failed" and "which one?".
type draftMentions struct {
	users     *provider.UsersCache
	groups    []slack.UserGroup
	loaded    bool
	groupsErr error
	ambiguous []string
	load      func() ([]slack.UserGroup, error)
}

func (ch *ConversationsHandler) newDraftMentions(ctx context.Context) *draftMentions {
	return &draftMentions{
		users: ch.apiProvider.ProvideUsersMap(),
		load: func() ([]slack.UserGroup, error) {
			return ch.apiProvider.Slack().GetUserGroupsContext(ctx)
		},
	}
}

func (m *draftMentions) resolve(name string) map[string]any {
	if m.users == nil || len(m.users.Users) == 0 {
		// Without the user cache (startup warmup or --no-cache), do not fall
		// back to user groups: a bare @name meant for a person could otherwise
		// notify a whole group.
		return nil
	}
	userID, ambiguous := lookupUserByName(m.users, name)
	if userID != "" {
		return map[string]any{"type": "user", "user_id": userID}
	}
	if ambiguous {
		// The writer meant one of these people; a user group that happens to
		// share the handle would notify a whole team instead.
		tag := "@" + name
		if !slices.Contains(m.ambiguous, tag) {
			m.ambiguous = append(m.ambiguous, tag)
		}
		return nil
	}
	if !m.loaded {
		m.loaded = true
		m.groups, m.groupsErr = m.load()
	}
	for _, group := range m.groups {
		if group.DateDelete == 0 && strings.EqualFold(group.Handle, name) {
			return map[string]any{"type": "usergroup", "usergroup_id": group.ID}
		}
	}
	return nil
}

// lookupUserByName returns the ID of the one active user whose username equals
// name, or else whose display name does (case-insensitive). It returns "" when
// nobody matches, and "" with ambiguous set when more than one user does, so a
// mention never lands on a guess.
func lookupUserByName(users *provider.UsersCache, name string) (id string, ambiguous bool) {
	if users == nil {
		return "", false
	}
	unique := func(match func(slack.User) bool) (id string, ambiguous bool) {
		for userID, user := range users.Users {
			if user.Deleted || !match(user) {
				continue
			}
			if id != "" && id != userID {
				return "", true
			}
			id = userID
		}
		return id, false
	}
	if id, ambiguous = unique(func(u slack.User) bool { return strings.EqualFold(u.Name, name) }); id != "" || ambiguous {
		return id, ambiguous
	}
	return unique(func(u slack.User) bool {
		return strings.EqualFold(u.Profile.DisplayName, name) || strings.EqualFold(u.Profile.DisplayNameNormalized, name)
	})
}
