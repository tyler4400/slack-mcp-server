package handler

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/require"
)

func marshalBlocksJSON(t *testing.T, blocks []slack.Block) string {
	t.Helper()
	b, err := json.Marshal(blocks)
	require.NoError(t, err)
	assertNoEmptyRichTextNodes(t, b)
	return string(b)
}

// assertNoEmptyRichTextNodes enforces Slack Block Kit's invariant that no
// rich_text text element has an empty string, which would trigger invalid_blocks.
func assertNoEmptyRichTextNodes(t *testing.T, raw []byte) {
	t.Helper()
	var parsed any
	require.NoError(t, json.Unmarshal(raw, &parsed))
	var walk func(v any)
	walk = func(v any) {
		switch node := v.(type) {
		case []any:
			for _, item := range node {
				walk(item)
			}
		case map[string]any:
			if node["type"] == "text" {
				textVal, ok := node["text"].(string)
				require.True(t, ok, "text element missing string text field: %#v", node)
				require.NotEmpty(t, textVal, "Slack rejects empty rich_text text elements: %#v", node)
			}
			if elems, ok := node["elements"]; ok {
				walk(elems)
			}
		}
	}
	walk(parsed)
}

func TestUnitConvertMarkdownInlineCodeCJKAndEdges(t *testing.T) {
	t.Run("CJK full-width colon before inline code leaves no backticks", func(t *testing.T) {
		blocks, err := convertMarkdownToSlackBlocks("行内代码：`fmt.Println(\"hi\")`")
		require.NoError(t, err)

		got := marshalBlocksJSON(t, blocks)
		require.NotContains(t, got, "`")
		require.JSONEq(t, `[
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
			}
		]`, got)
	})

	t.Run("inline code surrounded by CJK chars and multiple spans", func(t *testing.T) {
		blocks, err := convertMarkdownToSlackBlocks("调用`foo()`函数，再检查`bar`（见`baz.go`）。")
		require.NoError(t, err)

		got := marshalBlocksJSON(t, blocks)
		require.NotContains(t, got, "`")
		require.JSONEq(t, `[
			{
				"type": "rich_text",
				"elements": [
					{
						"type": "rich_text_section",
						"elements": [
							{"type": "text", "text": "调用"},
							{"type": "text", "text": "foo()", "style": {"code": true}},
							{"type": "text", "text": "函数，再检查"},
							{"type": "text", "text": "bar", "style": {"code": true}},
							{"type": "text", "text": "（见"},
							{"type": "text", "text": "baz.go", "style": {"code": true}},
							{"type": "text", "text": "）。"}
						]
					}
				]
			}
		]`, got)
	})

	t.Run("double-backtick inline code preserves inner backtick", func(t *testing.T) {
		blocks, err := convertMarkdownToSlackBlocks("示例：`` `inner` ``")
		require.NoError(t, err)

		got := marshalBlocksJSON(t, blocks)
		require.JSONEq(t, `[
			{
				"type": "rich_text",
				"elements": [
					{
						"type": "rich_text_section",
						"elements": [
							{"type": "text", "text": "示例："},
							{"type": "text", "text": "` + "`inner`" + `", "style": {"code": true}}
						]
					}
				]
			}
		]`, got)
	})

	t.Run("inline code does not parse mentions or bold inside backticks", func(t *testing.T) {
		blocks, err := convertMarkdownToSlackBlocks("字面量：`<@U12345678>` 和 `**not bold**`")
		require.NoError(t, err)

		got := marshalBlocksJSON(t, blocks)
		require.JSONEq(t, `[
			{
				"type": "rich_text",
				"elements": [
					{
						"type": "rich_text_section",
						"elements": [
							{"type": "text", "text": "字面量："},
							{"type": "text", "text": "<@U12345678>", "style": {"code": true}},
							{"type": "text", "text": " 和 "},
							{"type": "text", "text": "**not bold**", "style": {"code": true}}
						]
					}
				]
			}
		]`, got)
	})

	t.Run("bold inline code combines styles", func(t *testing.T) {
		blocks, err := convertMarkdownToSlackBlocks("运行 **`go test ./...`**")
		require.NoError(t, err)

		got := marshalBlocksJSON(t, blocks)
		require.JSONEq(t, `[
			{
				"type": "rich_text",
				"elements": [
					{
						"type": "rich_text_section",
						"elements": [
							{"type": "text", "text": "运行 "},
							{"type": "text", "text": "go test ./...", "style": {"bold": true, "code": true}}
						]
					}
				]
			}
		]`, got)
	})
}

func TestUnitConvertMarkdownFencedCodeBlocksAndLanguage(t *testing.T) {
	t.Run("go fenced code block carries language and preserves newlines", func(t *testing.T) {
		md := "```go\npackage main\n\nfunc main() {\n\tfmt.Println(\"hi\")\n}\n```"
		blocks, err := convertMarkdownToSlackBlocks(md)
		require.NoError(t, err)

		got := marshalBlocksJSON(t, blocks)
		require.JSONEq(t, `[
			{
				"type": "rich_text",
				"elements": [
					{
						"type": "rich_text_preformatted",
						"border": 0,
						"language": "go",
						"elements": [
							{"type": "text", "text": "package main\n\nfunc main() {\n\tfmt.Println(\"hi\")\n}"}
						]
					}
				]
			}
		]`, got)
	})

	t.Run("json fenced code block carries language", func(t *testing.T) {
		md := "```JSON\n{\n  \"ok\": true\n}\n```"
		blocks, err := convertMarkdownToSlackBlocks(md)
		require.NoError(t, err)

		got := marshalBlocksJSON(t, blocks)
		require.JSONEq(t, `[
			{
				"type": "rich_text",
				"elements": [
					{
						"type": "rich_text_preformatted",
						"border": 0,
						"language": "json",
						"elements": [
							{"type": "text", "text": "{\n  \"ok\": true\n}"}
						]
					}
				]
			}
		]`, got)
	})

	t.Run("unlabeled fenced code block omits language field", func(t *testing.T) {
		md := "```\nline 1\nline 2\n```"
		blocks, err := convertMarkdownToSlackBlocks(md)
		require.NoError(t, err)

		got := marshalBlocksJSON(t, blocks)
		require.NotContains(t, got, `"language"`)
		require.JSONEq(t, `[
			{
				"type": "rich_text",
				"elements": [
					{
						"type": "rich_text_preformatted",
						"border": 0,
						"elements": [
							{"type": "text", "text": "line 1\nline 2"}
						]
					}
				]
			}
		]`, got)
	})

	t.Run("empty fenced code block is skipped without empty text error", func(t *testing.T) {
		blocks, err := convertMarkdownToSlackBlocks("```go\n```")
		require.NoError(t, err)
		require.Empty(t, blocks)
	})
}

func TestUnitConvertMarkdownPreservesExistingFeatures(t *testing.T) {
	t.Run("bold italic strikethrough links and mentions together with inline code", func(t *testing.T) {
		md := "请 <@U01234567> 和 <!here> 检查 **加粗**、*斜体*、~~删除~~、[文档](https://example.com) 以及 <#C09876543|general> 里的 `fmt.Println(\"hi\")`"
		blocks, err := convertMarkdownToSlackBlocks(md)
		require.NoError(t, err)

		got := marshalBlocksJSON(t, blocks)
		require.JSONEq(t, `[
			{
				"type": "rich_text",
				"elements": [
					{
						"type": "rich_text_section",
						"elements": [
							{"type": "text", "text": "请 "},
							{"type": "user", "user_id": "U01234567"},
							{"type": "text", "text": " 和 "},
							{"type": "broadcast", "range": "here"},
							{"type": "text", "text": " 检查 "},
							{"type": "text", "text": "加粗", "style": {"bold": true}},
							{"type": "text", "text": "、"},
							{"type": "text", "text": "斜体", "style": {"italic": true}},
							{"type": "text", "text": "、"},
							{"type": "text", "text": "删除", "style": {"strike": true}},
							{"type": "text", "text": "、"},
							{"type": "link", "url": "https://example.com", "text": "文档"},
							{"type": "text", "text": " 以及 "},
							{"type": "channel", "channel_id": "C09876543"},
							{"type": "text", "text": " 里的 "},
							{"type": "text", "text": "fmt.Println(\"hi\")", "style": {"code": true}}
						]
					}
				]
			}
		]`, got)
	})

	t.Run("Slack-style links and usergroup mentions", func(t *testing.T) {
		md := "见 <https://slack.com|Slack 官网> 与 <!subteam^S12345678|@eng> 和 <@W99999999|alice@acme.com>"
		blocks, err := convertMarkdownToSlackBlocks(md)
		require.NoError(t, err)

		got := marshalBlocksJSON(t, blocks)
		require.JSONEq(t, `[
			{
				"type": "rich_text",
				"elements": [
					{
						"type": "rich_text_section",
						"elements": [
							{"type": "text", "text": "见 "},
							{"type": "link", "url": "https://slack.com", "text": "Slack 官网"},
							{"type": "text", "text": " 与 "},
							{"type": "usergroup", "usergroup_id": "S12345678"},
							{"type": "text", "text": " 和 "},
							{"type": "user", "user_id": "W99999999"}
						]
					}
				]
			}
		]`, got)
	})

	t.Run("nested bullet and ordered lists with inline code bold links and mentions", func(t *testing.T) {
		md := strings.Join([]string{
			"- **第一项**：运行`go test`",
			"  - 子项：通知 <@U11111111>",
			"- [链接](https://example.com)",
			"",
			"1. 步骤一",
			"2. 步骤二",
		}, "\n")
		blocks, err := convertMarkdownToSlackBlocks(md)
		require.NoError(t, err)

		got := marshalBlocksJSON(t, blocks)
		require.JSONEq(t, `[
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
									{"type": "text", "text": "第一项", "style": {"bold": true}},
									{"type": "text", "text": "：运行"},
									{"type": "text", "text": "go test", "style": {"code": true}}
								]
							}
						]
					},
					{
						"type": "rich_text_list",
						"style": "bullet",
						"indent": 1,
						"border": 0,
						"offset": 0,
						"elements": [
							{
								"type": "rich_text_section",
								"elements": [
									{"type": "text", "text": "子项：通知 "},
									{"type": "user", "user_id": "U11111111"}
								]
							}
						]
					},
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
									{"type": "link", "url": "https://example.com", "text": "链接"}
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
						"type": "rich_text_list",
						"style": "ordered",
						"indent": 0,
						"border": 0,
						"offset": 0,
						"elements": [
							{
								"type": "rich_text_section",
								"elements": [
									{"type": "text", "text": "步骤一"}
								]
							},
							{
								"type": "rich_text_section",
								"elements": [
									{"type": "text", "text": "步骤二"}
								]
							}
						]
					}
				]
			}
		]`, got)
	})

	t.Run("blockquote preserves inline code and bold", func(t *testing.T) {
		blocks, err := convertMarkdownToSlackBlocks("> 注意：**不要**漏掉`config.yaml`")
		require.NoError(t, err)

		got := marshalBlocksJSON(t, blocks)
		require.JSONEq(t, `[
			{
				"type": "rich_text",
				"elements": [
					{
						"type": "rich_text_quote",
						"elements": [
							{"type": "text", "text": "注意："},
							{"type": "text", "text": "不要", "style": {"bold": true}},
							{"type": "text", "text": "漏掉"},
							{"type": "text", "text": "config.yaml", "style": {"code": true}}
						]
					}
				]
			}
		]`, got)
	})

	t.Run("headings and soft line breaks and relative links", func(t *testing.T) {
		md := "# 标题\n\n第一行\n第二行\n\n[本地文件](README.md)"
		blocks, err := convertMarkdownToSlackBlocks(md)
		require.NoError(t, err)

		got := marshalBlocksJSON(t, blocks)
		require.JSONEq(t, `[
			{
				"type": "header",
				"text": {"type": "plain_text", "text": "标题", "emoji": true}
			},
			{
				"type": "rich_text",
				"elements": [
					{
						"type": "rich_text_section",
						"elements": [
							{"type": "text", "text": "第一行\n第二行"}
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
							{"type": "text", "text": "本地文件"}
						]
					}
				]
			}
		]`, got)
	})

	t.Run("heading with inline code falls back to bold rich_text so code renders", func(t *testing.T) {
		blocks, err := convertMarkdownToSlackBlocks("## 修复 `fmt.Println`")
		require.NoError(t, err)

		got := marshalBlocksJSON(t, blocks)
		require.NotContains(t, got, "`")
		require.JSONEq(t, `[
			{
				"type": "rich_text",
				"elements": [
					{
						"type": "rich_text_section",
						"elements": [
							{"type": "text", "text": "修复 ", "style": {"bold": true}},
							{"type": "text", "text": "fmt.Println", "style": {"bold": true, "code": true}}
						]
					}
				]
			}
		]`, got)
	})
}
