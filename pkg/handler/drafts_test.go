package handler

import (
	"encoding/json"
	"testing"

	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnitMarkdownToRichText(t *testing.T) {
	blocks, unresolved := markdownToRichText("Hi team,\n\n**1. Heading (attached)**\n- first **bold** item\n- see [docs](https://example.com)\n  - nested `code`\n\nClosing line.", nil)
	require.Empty(t, unresolved)
	require.Len(t, blocks, 1)
	elements := blocks[0]["elements"].([]map[string]any)
	require.Len(t, elements, 4)

	assert.Equal(t, "rich_text_section", elements[0]["type"])
	first := elements[0]["elements"].([]map[string]any)
	assert.Equal(t, "Hi team,\n\n", first[0]["text"])
	assert.Equal(t, "1. Heading (attached)", first[1]["text"])
	assert.Equal(t, map[string]any{"bold": true}, first[1]["style"])

	assert.Equal(t, "rich_text_list", elements[1]["type"])
	assert.Equal(t, 0, elements[1]["indent"])
	assert.Len(t, elements[1]["elements"], 2)
	assert.Equal(t, 1, elements[2]["indent"])

	last := elements[3]["elements"].([]map[string]any)
	assert.Equal(t, "Closing line.", last[0]["text"])

	raw, err := json.Marshal(blocks)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"text":"docs","type":"link","url":"https://example.com"`)
	assert.Contains(t, string(raw), `"style":{"code":true}`)
}

func TestUnitMarkdownToRichTextMentions(t *testing.T) {
	resolve := func(name string) map[string]any {
		switch name {
		case "alice":
			return map[string]any{"type": "user", "user_id": "U777"}
		case "oncall":
			return map[string]any{"type": "usergroup", "usergroup_id": "S42"}
		}
		return nil
	}
	text := "cc <@U123|bob> <!subteam^S1|@team> <#C9|general> <!here> @alice, @oncall and @here.\n" +
		"mail a@b.com, `@alice in code`, @nobody."
	blocks, unresolved := markdownToRichText(text, resolve)
	assert.Equal(t, []string{"@nobody"}, unresolved)

	section := blocks[0]["elements"].([]map[string]any)[0]["elements"].([]map[string]any)
	var mentions []map[string]any
	for _, element := range section {
		if element["type"] != "text" {
			mentions = append(mentions, element)
		}
	}
	assert.Equal(t, []map[string]any{
		{"type": "user", "user_id": "U123"},
		{"type": "usergroup", "usergroup_id": "S1"},
		{"type": "channel", "channel_id": "C9"},
		{"type": "broadcast", "range": "here"},
		{"type": "user", "user_id": "U777"},
		{"type": "usergroup", "usergroup_id": "S42"},
		{"type": "broadcast", "range": "here"},
	}, mentions)
	assert.Contains(t, section, map[string]any{"type": "text", "text": "@alice in code", "style": map[string]any{"code": true}}, "code is not parsed")

	raw, err := json.Marshal(blocks)
	require.NoError(t, err)
	// Trailing punctuation stays text; e-mail addresses and unknown names stay literal.
	assert.Contains(t, string(raw), `"text":".\nmail a@b.com, "`)
	assert.Contains(t, string(raw), `"text":", @nobody."`)
}

func TestUnitRichTextPreview(t *testing.T) {
	raw := `[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"Hello"},{"type":"link","text":"there","url":"https://x"}]},{"type":"rich_text_list","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"item"}]}]}]}]`
	var blocks any
	require.NoError(t, json.Unmarshal([]byte(raw), &blocks))
	assert.Equal(t, "Hellothere item", richTextPreview(blocks, 100))
	assert.Equal(t, "Hello…", richTextPreview(blocks, 5))

	withMentions := `[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"hi "},{"type":"user","user_id":"U1"},{"type":"text","text":" "},{"type":"broadcast","range":"here"}]}]}]`
	require.NoError(t, json.Unmarshal([]byte(withMentions), &blocks))
	assert.Equal(t, "hi <@U1> <!here>", richTextPreview(blocks, 100))
}

func TestUnitLookupUserByName(t *testing.T) {
	users := &provider.UsersCache{
		Users: map[string]slack.User{
			"U1": {ID: "U1", Name: "xunwei.zheng", Profile: slack.UserProfile{DisplayName: "Xunwei"}},
			"U2": {ID: "U2", Name: "sam.lee", Profile: slack.UserProfile{DisplayName: "Sam"}},
			"U3": {ID: "U3", Name: "sam.kim", Profile: slack.UserProfile{DisplayName: "Sam"}},
			"U4": {ID: "U4", Name: "gone", Deleted: true},
		},
		UsersInv: map[string]string{"xunwei.zheng": "U1", "sam.lee": "U2", "sam.kim": "U3", "gone": "U4"},
	}
	lookup := func(users *provider.UsersCache, name string) string {
		id, _ := lookupUserByName(users, name)
		return id
	}
	assert.Equal(t, "U1", lookup(users, "xunwei.zheng"))
	assert.Equal(t, "U1", lookup(users, "Xunwei.Zheng"), "username, case-insensitive")
	assert.Equal(t, "U1", lookup(users, "xunwei"), "display name, case-insensitive")
	assert.Equal(t, "", lookup(users, "gone"), "deleted users never match")
	assert.Equal(t, "", lookup(nil, "xunwei"))

	id, ambiguous := lookupUserByName(users, "sam")
	assert.Equal(t, "", id)
	assert.True(t, ambiguous, "two people show as Sam")
	_, ambiguous = lookupUserByName(users, "nobody")
	assert.False(t, ambiguous, "unknown is not ambiguous")

	// A username beats someone else's identical display name.
	users.Users["U5"] = slack.User{ID: "U5", Name: "bob", Profile: slack.UserProfile{DisplayName: "robert"}}
	users.Users["U6"] = slack.User{ID: "U6", Name: "robert"}
	assert.Equal(t, "U6", lookup(users, "robert"))
}

func TestUnitDraftMentionsAmbiguousUserSkipsGroups(t *testing.T) {
	groupsLoaded := false
	mentions := &draftMentions{
		users: &provider.UsersCache{Users: map[string]slack.User{
			"U2": {ID: "U2", Name: "sam.lee", Profile: slack.UserProfile{DisplayName: "Sam"}},
			"U3": {ID: "U3", Name: "sam.kim", Profile: slack.UserProfile{DisplayName: "Sam"}},
		}},
		load: func() ([]slack.UserGroup, error) {
			groupsLoaded = true
			return []slack.UserGroup{{ID: "S1", Handle: "sam"}, {ID: "S2", Handle: "ops"}}, nil
		},
	}
	assert.Nil(t, mentions.resolve("sam"), "two users named Sam: neither them nor the @sam group")
	assert.Equal(t, []string{"@sam"}, mentions.ambiguous)
	assert.False(t, groupsLoaded)

	assert.Equal(t, map[string]any{"type": "usergroup", "usergroup_id": "S2"}, mentions.resolve("ops"))
	assert.Equal(t, []string{"@sam"}, mentions.ambiguous)
	// Repeated ambiguous mentions are deduplicated.
	assert.Nil(t, mentions.resolve("sam"))
	assert.Equal(t, []string{"@sam"}, mentions.ambiguous)
}

func TestUnitDraftMentionsEmptyUsersSkipsGroups(t *testing.T) {
	groupsLoaded := false
	mentions := &draftMentions{
		users: &provider.UsersCache{Users: map[string]slack.User{}},
		load: func() ([]slack.UserGroup, error) {
			groupsLoaded = true
			return []slack.UserGroup{{ID: "S2", Handle: "ops"}}, nil
		},
	}
	assert.Nil(t, mentions.resolve("ops"), "empty user cache must not fall back to user groups")
	assert.False(t, groupsLoaded)
}

func TestUnitMarkdownToRichTextCodeAndBold(t *testing.T) {
	resolve := func(name string) map[string]any {
		if name == "alice" {
			return map[string]any{"type": "user", "user_id": "U777"}
		}
		return nil
	}
	text := "**cc @alice** see @scope/pkg and https://x.io/?u=@bob\n```go\n@Override\nfunc f() {}\n```\nafter ```one @liner```"
	blocks, unresolved := markdownToRichText(text, resolve)
	assert.Empty(t, unresolved, "code, package scopes and URL parameters are not mentions")

	elements := blocks[0]["elements"].([]map[string]any)
	require.Len(t, elements, 3)
	first := elements[0]["elements"].([]map[string]any)
	assert.Equal(t, map[string]any{"type": "text", "text": "cc ", "style": map[string]any{"bold": true}}, first[0])
	assert.Equal(t, map[string]any{"type": "user", "user_id": "U777", "style": map[string]any{"bold": true}}, first[1])
	assert.Equal(t, "rich_text_preformatted", elements[1]["type"])
	assert.Equal(t, "@Override\nfunc f() {}", elements[1]["elements"].([]map[string]any)[0]["text"])
	assert.Equal(t, "rich_text_section", elements[2]["type"])

	_, unresolved = markdownToRichText("```\nunclosed @nobody", resolve)
	assert.Empty(t, unresolved)
}

func TestUnitDraftFileUploadsEnabled(t *testing.T) {
	t.Setenv("SLACK_MCP_DRAFTS_FILE_UPLOAD", "")
	assert.False(t, draftFileUploadsEnabled())
	t.Setenv("SLACK_MCP_DRAFTS_FILE_UPLOAD", "true")
	assert.True(t, draftFileUploadsEnabled())
}

func TestUnitIsAttachedDraft(t *testing.T) {
	assert.True(t, isAttachedDraft(map[string]any{"is_from_composer": false}))
	assert.False(t, isAttachedDraft(map[string]any{"is_from_composer": true}))
}

func TestUnitDraftsToolConfig(t *testing.T) {
	t.Setenv("SLACK_MCP_DRAFTS_TOOL", "")
	t.Setenv("SLACK_MCP_ENABLED_TOOLS", "")
	_, err := draftsToolConfig()
	assert.Error(t, err)
	t.Setenv("SLACK_MCP_ENABLED_TOOLS", "drafts_create")
	config, err := draftsToolConfig()
	assert.NoError(t, err)
	assert.Equal(t, "true", config)
	t.Setenv("SLACK_MCP_DRAFTS_TOOL", "C123")
	config, err = draftsToolConfig()
	assert.NoError(t, err)
	assert.Equal(t, "C123", config)
}
