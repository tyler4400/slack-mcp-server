package handler

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/slack-go/slack"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

const slackHeaderMaxRunes = 150

var slackMarkdownParser = goldmark.New(
	goldmark.WithExtensions(
		extension.Strikethrough,
		extension.Linkify,
	),
)

// slackTokenPattern matches Slack-native inline tokens inside plain text runs:
//   - user mention:      <@U12345> or <@W12345|name>
//   - usergroup mention: <!subteam^S12345> or <!subteam^S12345|@team>
//   - channel mention:   <#C12345> or <#G12345|general>
//   - broadcast mention: <!here>, <!channel>, <!everyone> (with optional |label)
//   - Slack link:        <https://example.com|label> or <https://example.com>
var slackTokenPattern = regexp.MustCompile(
	`<@([UW][A-Z0-9]+)(?:\|[^>]*)?>` +
		`|<!subteam\^(S[A-Z0-9]+)(?:\|[^>]*)?>` +
		`|<#([CG][A-Z0-9]+)(?:\|[^>]*)?>` +
		`|<!(here|channel|everyone)(?:\|[^>]*)?>` +
		`|<(https?://[^|>\s]+)(?:\|([^>]+))?>`,
)

var markdownReferenceOrEscape = regexp.MustCompile(`\\[[:punct:]]|&(?:[A-Za-z][A-Za-z0-9]*|#[0-9]{1,7}|#[xX][[:xdigit:]]{1,6});`)

// Match on the source once so an escaped ampersand or the result of decoding
// a reference cannot start another reference or escape.
func decodeMarkdownText(s string) string {
	if !strings.ContainsAny(s, `\&`) {
		return s
	}
	return markdownReferenceOrEscape.ReplaceAllStringFunc(s, func(token string) string {
		switch {
		case token[0] == '\\':
			return string(util.UnescapePunctuations([]byte(token)))
		case token[1] == '#':
			// Goldmark's numeric resolver treats a leading zero as octal.
			if token[2] == '0' {
				n, _ := strconv.Atoi(token[2 : len(token)-1])
				return string(util.ToValidRune(rune(n)))
			}
			return string(util.ResolveNumericReferences([]byte(token)))
		default:
			return string(util.ResolveEntityNames([]byte(token)))
		}
	})
}

func literalText(s string) string { return s }

// richTextPreformatted mirrors Slack's rich_text_preformatted element with the
// optional language field (added in Slack Block Kit's March 2026 rich text
// update, not yet present on slack-go/slack v0.19.0's RichTextPreformatted).
type richTextPreformatted struct {
	Type     slack.RichTextElementType      `json:"type"`
	Elements []slack.RichTextSectionElement `json:"elements"`
	Border   int                            `json:"border"`
	Language string                         `json:"language,omitempty"`
}

func (p *richTextPreformatted) RichTextElementType() slack.RichTextElementType {
	return p.Type
}

// convertMarkdownToSlackBlocks converts standard Markdown (with Slack inline
// tokens such as <@U...>) into Slack Block Kit blocks.
//
// Paragraphs are emitted as rich_text blocks (rich_text_section) instead of
// mrkdwn section blocks so inline code uses explicit style:{code:true} elements
// and never leaks raw backticks next to CJK characters or punctuation.
// Fenced code blocks preserve their language tag on rich_text_preformatted.
func convertMarkdownToSlackBlocks(markdown string) ([]slack.Block, error) {
	normalized := strings.ReplaceAll(markdown, "\r\n", "\n")
	source := []byte(normalized)
	doc := slackMarkdownParser.Parser().Parse(text.NewReader(source))

	var blocks []slack.Block

	for child := doc.FirstChild(); child != nil; child = child.NextSibling() {
		switch child.Kind() {
		case ast.KindHeading:
			if blk := buildHeadingBlock(child.(*ast.Heading), source); blk != nil {
				blocks = append(blocks, blk)
			}

		case ast.KindParagraph:
			elements := parseRichTextInline(child, source)
			if len(elements) > 0 {
				blocks = append(blocks, &slack.RichTextBlock{
					Type: slack.MBTRichText,
					Elements: []slack.RichTextElement{
						&slack.RichTextSection{
							Type:     slack.RTESection,
							Elements: elements,
						},
					},
				})
			}

		case ast.KindList:
			listElems := collectRichTextList(child.(*ast.List), source, 0)
			if len(listElems) > 0 {
				blocks = append(blocks, &slack.RichTextBlock{
					Type:     slack.MBTRichText,
					Elements: listElems,
				})
			}

		case ast.KindFencedCodeBlock:
			code := child.(*ast.FencedCodeBlock)
			lang := strings.ToLower(strings.TrimSpace(string(code.Language(source))))
			if blk := buildPreformattedBlock(extractBlockLines(code, source), lang); blk != nil {
				blocks = append(blocks, blk)
			}

		case ast.KindCodeBlock:
			if blk := buildPreformattedBlock(extractBlockLines(child, source), ""); blk != nil {
				blocks = append(blocks, blk)
			}

		case ast.KindBlockquote:
			if blk := buildBlockquoteBlock(child.(*ast.Blockquote), source); blk != nil {
				blocks = append(blocks, blk)
			}

		case ast.KindThematicBreak:
			blocks = append(blocks, &slack.DividerBlock{Type: slack.MBTDivider})

		case ast.KindHTMLBlock:
			rawText := strings.TrimSuffix(extractBlockLines(child, source), "\n")
			if elements := expandSlackTokens(rawText, nil, literalText); len(elements) > 0 {
				blocks = append(blocks, &slack.RichTextBlock{
					Type: slack.MBTRichText,
					Elements: []slack.RichTextElement{
						&slack.RichTextSection{
							Type:     slack.RTESection,
							Elements: elements,
						},
					},
				})
			}
		}
	}

	return blocks, nil
}

func buildHeadingBlock(heading *ast.Heading, source []byte) slack.Block {
	plain := strings.TrimSpace(extractPlainText(heading, source))
	if plain == "" {
		return nil
	}
	// HeaderBlock only accepts plain_text (<=150 runes) and does not expand
	// Slack mentions or code spans; fall back to bold rich_text when needed.
	if utf8.RuneCountInString(plain) > slackHeaderMaxRunes || slackTokenPattern.MatchString(plain) || hasCodeSpan(heading) {
		elements := parseRichTextInlineWithBaseStyle(heading, source, slack.RichTextSectionTextStyle{Bold: true})
		if len(elements) == 0 {
			return nil
		}
		return &slack.RichTextBlock{
			Type: slack.MBTRichText,
			Elements: []slack.RichTextElement{
				&slack.RichTextSection{
					Type:     slack.RTESection,
					Elements: elements,
				},
			},
		}
	}
	emojiEnabled := true
	return &slack.HeaderBlock{
		Type: slack.MBTHeader,
		Text: &slack.TextBlockObject{
			Type:  slack.PlainTextType,
			Text:  plain,
			Emoji: &emojiEnabled,
		},
	}
}

func buildPreformattedElement(codeText, language string) *richTextPreformatted {
	codeText = strings.TrimSuffix(codeText, "\n")
	if codeText == "" {
		return nil
	}
	return &richTextPreformatted{
		Type: slack.RTEPreformatted,
		Elements: []slack.RichTextSectionElement{
			&slack.RichTextSectionTextElement{
				Type: slack.RTSEText,
				Text: codeText,
			},
		},
		Border:   0,
		Language: language,
	}
}

func buildPreformattedBlock(codeText, language string) slack.Block {
	pre := buildPreformattedElement(codeText, language)
	if pre == nil {
		return nil
	}
	return &slack.RichTextBlock{
		Type:     slack.MBTRichText,
		Elements: []slack.RichTextElement{pre},
	}
}

func buildBlockquoteBlock(quote *ast.Blockquote, source []byte) slack.Block {
	var quoteElements []slack.RichTextSectionElement
	for child := quote.FirstChild(); child != nil; child = child.NextSibling() {
		var childElems []slack.RichTextSectionElement
		switch child.Kind() {
		case ast.KindBlockquote:
			// Flatten nested blockquote text cleanly.
			if inner := buildBlockquoteBlock(child.(*ast.Blockquote), source); inner != nil {
				if rtb, ok := inner.(*slack.RichTextBlock); ok && len(rtb.Elements) > 0 {
					if q, ok := rtb.Elements[0].(*slack.RichTextQuote); ok {
						childElems = q.Elements
					}
				}
			}
		default:
			childElems = parseRichTextInline(child, source)
		}
		if len(childElems) == 0 {
			continue
		}
		if len(quoteElements) > 0 {
			quoteElements = appendRichTextElement(quoteElements, &slack.RichTextSectionTextElement{
				Type: slack.RTSEText,
				Text: "\n\n",
			})
		}
		for _, el := range childElems {
			quoteElements = appendRichTextElement(quoteElements, el)
		}
	}
	if len(quoteElements) == 0 {
		return nil
	}
	return &slack.RichTextBlock{
		Type: slack.MBTRichText,
		Elements: []slack.RichTextElement{
			&slack.RichTextQuote{
				Type:     slack.RTEQuote,
				Elements: quoteElements,
			},
		},
	}
}

type richTextListEntry struct {
	section      *slack.RichTextSection
	preformatted *richTextPreformatted
	indent       int
	style        slack.RichTextListElementType
}

func collectRichTextList(list *ast.List, source []byte, indent int) []slack.RichTextElement {
	items := collectRichTextListFlat(list, source, indent)
	return groupRichTextListItems(items)
}

func collectRichTextListFlat(list *ast.List, source []byte, indent int) []richTextListEntry {
	var items []richTextListEntry
	style := slack.RTEListBullet
	if list.IsOrdered() {
		style = slack.RTEListOrdered
	}

	for listItem := list.FirstChild(); listItem != nil; listItem = listItem.NextSibling() {
		if listItem.Kind() != ast.KindListItem {
			continue
		}
		var sectionElems []slack.RichTextSectionElement
		flushSection := func() {
			if len(sectionElems) == 0 {
				return
			}
			items = append(items, richTextListEntry{
				section: &slack.RichTextSection{
					Type:     slack.RTESection,
					Elements: sectionElems,
				},
				indent: indent,
				style:  style,
			})
			sectionElems = nil
		}

		for child := listItem.FirstChild(); child != nil; child = child.NextSibling() {
			switch child.Kind() {
			case ast.KindList:
				flushSection()
				nested := collectRichTextListFlat(child.(*ast.List), source, indent+1)
				items = append(items, nested...)
			case ast.KindFencedCodeBlock:
				flushSection()
				code := child.(*ast.FencedCodeBlock)
				lang := strings.ToLower(strings.TrimSpace(string(code.Language(source))))
				if pre := buildPreformattedElement(extractBlockLines(code, source), lang); pre != nil {
					items = append(items, richTextListEntry{preformatted: pre})
				}
			case ast.KindCodeBlock:
				flushSection()
				if pre := buildPreformattedElement(extractBlockLines(child, source), ""); pre != nil {
					items = append(items, richTextListEntry{preformatted: pre})
				}
			default:
				childElems := parseRichTextInline(child, source)
				if len(childElems) == 0 {
					continue
				}
				if len(sectionElems) > 0 {
					sectionElems = appendRichTextElement(sectionElems, &slack.RichTextSectionTextElement{
						Type: slack.RTSEText,
						Text: "\n",
					})
				}
				for _, el := range childElems {
					sectionElems = appendRichTextElement(sectionElems, el)
				}
			}
		}
		flushSection()
	}

	return items
}

func groupRichTextListItems(items []richTextListEntry) []slack.RichTextElement {
	if len(items) == 0 {
		return nil
	}
	var result []slack.RichTextElement
	var currentGroup []slack.RichTextElement
	var currentIndent int
	var currentStyle slack.RichTextListElementType

	flushGroup := func() {
		if len(currentGroup) > 0 {
			result = append(result, &slack.RichTextList{
				Type:     slack.RTEList,
				Style:    currentStyle,
				Indent:   currentIndent,
				Elements: currentGroup,
			})
			currentGroup = nil
		}
	}

	for _, item := range items {
		if item.preformatted != nil {
			flushGroup()
			result = append(result, item.preformatted)
			continue
		}
		if len(currentGroup) > 0 && (item.indent != currentIndent || item.style != currentStyle) {
			flushGroup()
		}
		if len(currentGroup) == 0 {
			currentIndent = item.indent
			currentStyle = item.style
		}
		currentGroup = append(currentGroup, item.section)
	}

	flushGroup()
	return result
}

func parseRichTextInline(n ast.Node, source []byte) []slack.RichTextSectionElement {
	return parseRichTextInlineWithBaseStyle(n, source, slack.RichTextSectionTextStyle{})
}

func parseRichTextInlineWithBaseStyle(n ast.Node, source []byte, baseStyle slack.RichTextSectionTextStyle) []slack.RichTextSectionElement {
	var elements []slack.RichTextSectionElement
	var textBuf strings.Builder
	var bufStyle slack.RichTextSectionTextStyle
	hasBuf := false

	flushBuf := func() {
		if !hasBuf {
			return
		}
		s := textBuf.String()
		textBuf.Reset()
		hasBuf = false
		if s == "" {
			return
		}
		stylePtr := cloneTextStyle(bufStyle)
		for _, el := range expandSlackTokens(s, stylePtr, decodeMarkdownText) {
			elements = appendRichTextElement(elements, el)
		}
	}

	writeText := func(s string, st slack.RichTextSectionTextStyle) {
		if s == "" {
			return
		}
		if hasBuf && bufStyle != st {
			flushBuf()
		}
		if !hasBuf {
			bufStyle = st
			hasBuf = true
		}
		textBuf.WriteString(s)
	}

	writeLiteral := func(s string, st slack.RichTextSectionTextStyle) {
		flushBuf()
		elements = appendRichTextElement(elements, &slack.RichTextSectionTextElement{
			Type:  slack.RTSEText,
			Text:  s,
			Style: cloneTextStyle(st),
		})
	}

	var walk func(node ast.Node, st slack.RichTextSectionTextStyle)
	walk = func(node ast.Node, st slack.RichTextSectionTextStyle) {
		if node == nil {
			return
		}
		switch node.Kind() {
		case ast.KindText:
			t := node.(*ast.Text)
			writeText(string(t.Segment.Value(source)), st)
			if t.SoftLineBreak() || t.HardLineBreak() {
				writeText("\n", st)
			}

		case ast.KindString:
			s := node.(*ast.String)
			writeText(string(s.Value), st)

		case ast.KindRawHTML:
			raw := node.(*ast.RawHTML)
			for i := 0; i < raw.Segments.Len(); i++ {
				seg := raw.Segments.At(i)
				writeLiteral(string(seg.Value(source)), st)
			}

		case ast.KindEmphasis:
			emp := node.(*ast.Emphasis)
			next := st
			if emp.Level == 2 {
				next.Bold = true
			} else {
				next.Italic = true
			}
			for c := node.FirstChild(); c != nil; c = c.NextSibling() {
				walk(c, next)
			}

		case east.KindStrikethrough:
			next := st
			next.Strike = true
			for c := node.FirstChild(); c != nil; c = c.NextSibling() {
				walk(c, next)
			}

		case ast.KindCodeSpan:
			st.Code = true
			writeLiteral(extractCodeSpanText(node, source), st)

		case ast.KindLink:
			flushBuf()
			link := node.(*ast.Link)
			dest := decodeMarkdownText(string(link.Destination))
			linkText, linkStyle := extractLinkTextAndStyle(link, source, st)
			if isValidSlackLinkURL(dest) {
				elements = appendRichTextElement(elements, &slack.RichTextSectionLinkElement{
					Type:  slack.RTSELink,
					URL:   dest,
					Text:  linkText,
					Style: cloneTextStyle(linkStyle),
				})
			} else if linkText != "" {
				writeLiteral(linkText, linkStyle)
			} else if dest != "" {
				writeLiteral(dest, st)
			}

		case ast.KindAutoLink:
			al := node.(*ast.AutoLink)
			rawURL := string(al.URL(source))
			// Goldmark can parse Slack tokens containing '@' (such as
			// <!subteam^S123|@eng> or <@U123|a@b.com>) as email autolinks.
			if slackTokenPattern.MatchString("<" + rawURL + ">") {
				writeText("<"+rawURL+">", st)
				return
			}
			flushBuf()
			if al.AutoLinkType == ast.AutoLinkEmail {
				rawURL = decodeMarkdownText(rawURL)
				elements = appendRichTextElement(elements, &slack.RichTextSectionLinkElement{
					Type:  slack.RTSELink,
					URL:   "mailto:" + rawURL,
					Text:  rawURL,
					Style: cloneTextStyle(st),
				})
				return
			}
			// Slack-style links <https://example.com|label> are parsed by Goldmark
			// as a single AutoLink whose URL contains '|'.
			linkURL, linkLabel, hasLabel := strings.Cut(rawURL, "|")
			linkURL = decodeMarkdownText(linkURL)
			if isValidSlackLinkURL(linkURL) {
				elem := &slack.RichTextSectionLinkElement{
					Type:  slack.RTSELink,
					URL:   linkURL,
					Style: cloneTextStyle(st),
				}
				if hasLabel && linkLabel != "" {
					elem.Text = decodeMarkdownText(linkLabel)
				}
				elements = appendRichTextElement(elements, elem)
			} else {
				writeText("<"+rawURL+">", st)
			}

		case ast.KindImage:
			img := node.(*ast.Image)
			alt := extractPlainText(img, source)
			dest := decodeMarkdownText(string(img.Destination))
			if isValidSlackLinkURL(dest) {
				flushBuf()
				elements = appendRichTextElement(elements, &slack.RichTextSectionLinkElement{
					Type:  slack.RTSELink,
					URL:   dest,
					Text:  alt,
					Style: cloneTextStyle(st),
				})
			} else if alt != "" {
				writeLiteral(alt, st)
			}

		default:
			for c := node.FirstChild(); c != nil; c = c.NextSibling() {
				walk(c, st)
			}
		}
	}

	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		walk(c, baseStyle)
	}
	flushBuf()

	return elements
}

// expandSlackTokens splits a plain text run into text and Slack mention/link
// rich_text elements before decoding their text, so &lt;!here&gt; stays literal.
func expandSlackTokens(s string, style *slack.RichTextSectionTextStyle, textValue func(string) string) []slack.RichTextSectionElement {
	var out []slack.RichTextSectionElement
	last := 0
	for _, m := range slackTokenPattern.FindAllStringSubmatchIndex(s, -1) {
		start := m[0]
		for start > 0 && s[start-1] == '\\' {
			start--
		}
		if (m[0]-start)%2 == 1 {
			continue // An escaped '<' belongs to the surrounding text.
		}
		var linkURL string
		if m[10] >= 0 {
			linkURL = textValue(s[m[10]:m[11]])
			if !isValidSlackLinkURL(linkURL) {
				continue
			}
		}
		if m[0] > last {
			out = append(out, &slack.RichTextSectionTextElement{
				Type:  slack.RTSEText,
				Text:  textValue(s[last:m[0]]),
				Style: copyStylePtr(style),
			})
		}
		switch {
		case m[2] >= 0:
			out = append(out, &slack.RichTextSectionUserElement{
				Type:   slack.RTSEUser,
				UserID: s[m[2]:m[3]],
				Style:  copyStylePtr(style),
			})
		case m[4] >= 0:
			out = append(out, &slack.RichTextSectionUserGroupElement{
				Type:        slack.RTSEUserGroup,
				UsergroupID: s[m[4]:m[5]],
			})
		case m[6] >= 0:
			out = append(out, &slack.RichTextSectionChannelElement{
				Type:      slack.RTSEChannel,
				ChannelID: s[m[6]:m[7]],
				Style:     copyStylePtr(style),
			})
		case m[8] >= 0:
			out = append(out, &slack.RichTextSectionBroadcastElement{
				Type:  slack.RTSEBroadcast,
				Range: s[m[8]:m[9]],
			})
		case m[10] >= 0:
			elem := &slack.RichTextSectionLinkElement{
				Type:  slack.RTSELink,
				URL:   linkURL,
				Style: copyStylePtr(style),
			}
			if m[12] >= 0 {
				elem.Text = textValue(s[m[12]:m[13]])
			}
			out = append(out, elem)
		}
		last = m[1]
	}
	if last < len(s) {
		out = append(out, &slack.RichTextSectionTextElement{
			Type:  slack.RTSEText,
			Text:  textValue(s[last:]),
			Style: copyStylePtr(style),
		})
	}
	return out
}

func appendRichTextElement(elements []slack.RichTextSectionElement, elem slack.RichTextSectionElement) []slack.RichTextSectionElement {
	if t, ok := elem.(*slack.RichTextSectionTextElement); ok {
		if t.Text == "" {
			return elements
		}
		if n := len(elements); n > 0 {
			if prev, ok := elements[n-1].(*slack.RichTextSectionTextElement); ok && stylesEqual(prev.Style, t.Style) {
				prev.Text += t.Text
				return elements
			}
		}
	}
	return append(elements, elem)
}

func extractBlockLines(node ast.Node, source []byte) string {
	var b strings.Builder
	lines := node.Lines()
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		b.Write(seg.Value(source))
	}
	return b.String()
}

func extractCodeSpanText(node ast.Node, source []byte) string {
	var b strings.Builder
	for c := node.FirstChild(); c != nil; c = c.NextSibling() {
		if t, ok := c.(*ast.Text); ok {
			b.Write(t.Segment.Value(source))
			if t.SoftLineBreak() {
				b.WriteByte(' ')
			}
		}
	}
	return b.String()
}

func extractPlainText(node ast.Node, source []byte) string {
	var b strings.Builder
	var walk func(ast.Node)
	walk = func(n ast.Node) {
		switch n.Kind() {
		case ast.KindText:
			t := n.(*ast.Text)
			b.WriteString(decodeMarkdownText(string(t.Segment.Value(source))))
			if t.SoftLineBreak() || t.HardLineBreak() {
				b.WriteByte('\n')
			}
		case ast.KindString:
			b.WriteString(decodeMarkdownText(string(n.(*ast.String).Value)))
		case ast.KindRawHTML:
			raw := n.(*ast.RawHTML)
			for i := 0; i < raw.Segments.Len(); i++ {
				seg := raw.Segments.At(i)
				b.Write(seg.Value(source))
			}
		case ast.KindCodeSpan:
			b.WriteString(extractCodeSpanText(n, source))
		default:
			for c := n.FirstChild(); c != nil; c = c.NextSibling() {
				walk(c)
			}
		}
	}
	for c := node.FirstChild(); c != nil; c = c.NextSibling() {
		walk(c)
	}
	return b.String()
}

func extractLinkTextAndStyle(link *ast.Link, source []byte, base slack.RichTextSectionTextStyle) (string, slack.RichTextSectionTextStyle) {
	style := base
	hasCode := false
	hasNonCodeText := false
	var b strings.Builder
	var walk func(ast.Node)
	walk = func(n ast.Node) {
		switch n.Kind() {
		case ast.KindText:
			t := n.(*ast.Text)
			s := decodeMarkdownText(string(t.Segment.Value(source)))
			if strings.TrimSpace(s) != "" {
				hasNonCodeText = true
			}
			b.WriteString(s)
			if t.SoftLineBreak() || t.HardLineBreak() {
				b.WriteByte(' ')
			}
		case ast.KindString:
			s := decodeMarkdownText(string(n.(*ast.String).Value))
			if strings.TrimSpace(s) != "" {
				hasNonCodeText = true
			}
			b.WriteString(s)
		case ast.KindEmphasis:
			emp := n.(*ast.Emphasis)
			if emp.Level == 2 {
				style.Bold = true
			} else {
				style.Italic = true
			}
			for c := n.FirstChild(); c != nil; c = c.NextSibling() {
				walk(c)
			}
		case east.KindStrikethrough:
			style.Strike = true
			for c := n.FirstChild(); c != nil; c = c.NextSibling() {
				walk(c)
			}
		case ast.KindCodeSpan:
			hasCode = true
			b.WriteString(extractCodeSpanText(n, source))
		default:
			for c := n.FirstChild(); c != nil; c = c.NextSibling() {
				walk(c)
			}
		}
	}
	for c := link.FirstChild(); c != nil; c = c.NextSibling() {
		walk(c)
	}
	if hasCode && !hasNonCodeText {
		style.Code = true
	}
	return b.String(), style
}

func hasCodeSpan(node ast.Node) bool {
	found := false
	_ = ast.Walk(node, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering && n.Kind() == ast.KindCodeSpan {
			found = true
			return ast.WalkStop, nil
		}
		return ast.WalkContinue, nil
	})
	return found
}

func isValidSlackLinkURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return u.Host != ""
	case "mailto", "tel", "slack":
		return u.Opaque != "" || u.Host != "" || u.Path != ""
	default:
		return false
	}
}

func cloneTextStyle(st slack.RichTextSectionTextStyle) *slack.RichTextSectionTextStyle {
	if !st.Bold && !st.Italic && !st.Strike && !st.Code {
		return nil
	}
	cp := st
	return &cp
}

func copyStylePtr(st *slack.RichTextSectionTextStyle) *slack.RichTextSectionTextStyle {
	if st == nil {
		return nil
	}
	cp := *st
	return &cp
}

func stylesEqual(a, b *slack.RichTextSectionTextStyle) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}
