package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/korotovsky/slack-mcp-server/pkg/authalert"
	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"
)

// Slack drafts (drafts.create, drafts.list, drafts.delete) are only served to a
// browser session token (xoxc + "d" cookie); OAuth tokens get
// not_allowed_token_type. The session comes from SLACK_MCP_XOXC_TOKEN and
// SLACK_MCP_XOXD_TOKEN when the server runs with browser tokens, otherwise from
// the command named in SLACK_MCP_SESSION_CREDS_COMMAND, which must print
// {"xoxc": "...", "d": "..."} on stdout. The session is kept in memory only and
// never logged.
//
// Attached files are uploaded with the same session and no channel, so they
// stay private until the user sends the draft.

const draftsAPIBase = "https://slack.com/api/"

type sessionCreds struct {
	Xoxc  string `json:"xoxc"`
	D     string `json:"d"`
	Error string `json:"error"`
}

var (
	sessionMu     sync.Mutex
	cachedSession *sessionCreds
)

func loadSession(ctx context.Context, refresh bool) (*sessionCreds, error) {
	sessionMu.Lock()
	defer sessionMu.Unlock()
	if cachedSession != nil && !refresh {
		return cachedSession, nil
	}
	if xoxc, xoxd := os.Getenv("SLACK_MCP_XOXC_TOKEN"), os.Getenv("SLACK_MCP_XOXD_TOKEN"); strings.HasPrefix(xoxc, "xoxc-") && xoxd != "" {
		cachedSession = &sessionCreds{Xoxc: xoxc, D: xoxd}
		return cachedSession, nil
	}
	command := strings.TrimSpace(os.Getenv("SLACK_MCP_SESSION_CREDS_COMMAND"))
	if command == "" {
		return nil, errors.New("drafts need a browser session: run with SLACK_MCP_XOXC_TOKEN and SLACK_MCP_XOXD_TOKEN, or set SLACK_MCP_SESSION_CREDS_COMMAND")
	}
	runCtx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	out, err := exec.CommandContext(runCtx, command).Output()
	var creds sessionCreds
	if jsonErr := json.Unmarshal(out, &creds); jsonErr != nil {
		if err != nil {
			return nil, fmt.Errorf("session credentials command failed: %v", err)
		}
		return nil, errors.New("session credentials command returned invalid output")
	}
	if creds.Error != "" {
		return nil, fmt.Errorf("session credentials: %s", creds.Error)
	}
	if !strings.HasPrefix(creds.Xoxc, "xoxc-") || creds.D == "" {
		return nil, errors.New("session credentials command returned no usable session")
	}
	cachedSession = &creds
	return cachedSession, nil
}

// draftsHTTPClient bounds every drafts/files call; uploads are at most 5 MB.
var draftsHTTPClient = &http.Client{Timeout: 60 * time.Second}

// draftFileUploadsEnabled gates file_paths: reading arbitrary local files and
// uploading them to Slack is off unless the server owner turns it on.
func draftFileUploadsEnabled() bool {
	value := strings.ToLower(strings.TrimSpace(os.Getenv("SLACK_MCP_DRAFTS_FILE_UPLOAD")))
	return value == "true" || value == "1" || value == "yes"
}

func sessionAPICall(ctx context.Context, method string, form url.Values) (map[string]any, error) {
	// A rejected session is read again once, but only a credentials command can
	// return a different one; environment tokens would just fail again.
	attempts := 1
	if strings.TrimSpace(os.Getenv("SLACK_MCP_SESSION_CREDS_COMMAND")) != "" {
		attempts = 2
	}
	for attempt := 0; attempt < attempts; attempt++ {
		creds, err := loadSession(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		body := url.Values{}
		for key, values := range form {
			body[key] = values
		}
		body.Set("token", creds.Xoxc)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, draftsAPIBase+method, strings.NewReader(body.Encode()))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Cookie", "d="+creds.D)
		resp, err := draftsHTTPClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("%s request failed: %w", method, err)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: reading response: %w", method, err)
		}
		var result map[string]any
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, fmt.Errorf("%s: HTTP %d, invalid JSON", method, resp.StatusCode)
		}
		if ok, _ := result["ok"].(bool); ok {
			return result, nil
		}
		slackErr, _ := result["error"].(string)
		if authalert.IsAuthError(slackErr) {
			if attempt+1 < attempts {
				continue // the desktop session rotated; read it again once
			}
			authalert.Report(slackErr)
		}
		return nil, fmt.Errorf("%s failed: %s", method, slackErr)
	}
	return nil, fmt.Errorf("%s failed: session rejected", method)
}

// uploadFilePrivately uploads a file with no channel, so it is not shared until
// a draft that references it is sent.
func uploadFilePrivately(ctx context.Context, name string, content []byte) (string, error) {
	ticket, err := sessionAPICall(ctx, "files.getUploadURLExternal", url.Values{
		"filename": {name},
		"length":   {strconv.Itoa(len(content))},
	})
	if err != nil {
		return "", err
	}
	uploadURL, _ := ticket["upload_url"].(string)
	fileID, _ := ticket["file_id"].(string)
	if uploadURL == "" || fileID == "" {
		return "", errors.New("files.getUploadURLExternal returned no upload URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, bytes.NewReader(content))
	if err != nil {
		return "", err
	}
	resp, err := draftsHTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("uploading %s: %w", name, err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("uploading %s: HTTP %d", name, resp.StatusCode)
	}
	files, _ := json.Marshal([]map[string]string{{"id": fileID, "title": name}})
	if _, err := sessionAPICall(ctx, "files.completeUploadExternal", url.Values{"files": {string(files)}}); err != nil {
		return "", err
	}
	return fileID, nil
}

// ---------- markdown to Slack rich_text ----------

// inlinePattern groups: 1 bold, 2 code, 3-4 link, 5 <@U…>, 6 <!subteam^S…>,
// 7 <#C…>, 8 <!here|channel|everyone>, 9 bare @name.
var inlinePattern = regexp.MustCompile(`\*\*(.+?)\*\*|` + "`([^`]+)`" + `|\[([^\]]+)\]\((https?://[^)\s]+)\)` +
	`|<@([UW][A-Z0-9]+)(?:\|[^>]*)?>` +
	`|<!subteam\^(S[A-Z0-9]+)(?:\|[^>]*)?>` +
	`|<#(C[A-Z0-9]+)(?:\|[^>]*)?>` +
	`|<!(here|channel|everyone)(?:\|[^>]*)?>` +
	`|@([A-Za-z0-9][A-Za-z0-9._-]*)`)

// inlineElements converts one line of text. Bare @names that resolve to no
// user or group stay as plain text and are appended to unresolved.
func inlineElements(line string, resolve mentionResolver, unresolved *[]string) []map[string]any {
	var elements []map[string]any
	last := 0
	for _, m := range inlinePattern.FindAllStringSubmatchIndex(line, -1) {
		var produced []map[string]any
		end := m[1]
		switch {
		case m[2] >= 0:
			// Bold text may itself hold mentions or links; style every piece.
			for _, element := range inlineElements(line[m[2]:m[3]], resolve, unresolved) {
				style, _ := element["style"].(map[string]any)
				if style == nil {
					style = map[string]any{}
				}
				style["bold"] = true
				element["style"] = style
				produced = append(produced, element)
			}
		case m[4] >= 0:
			produced = append(produced, map[string]any{"type": "text", "text": line[m[4]:m[5]], "style": map[string]any{"code": true}})
		case m[6] >= 0:
			produced = append(produced, map[string]any{"type": "link", "text": line[m[6]:m[7]], "url": line[m[8]:m[9]]})
		case m[10] >= 0:
			produced = append(produced, map[string]any{"type": "user", "user_id": line[m[10]:m[11]]})
		case m[12] >= 0:
			produced = append(produced, map[string]any{"type": "usergroup", "usergroup_id": line[m[12]:m[13]]})
		case m[14] >= 0:
			produced = append(produced, map[string]any{"type": "channel", "channel_id": line[m[14]:m[15]]})
		case m[16] >= 0:
			produced = append(produced, map[string]any{"type": "broadcast", "range": line[m[16]:m[17]]})
		default:
			if !isMentionBoundary(line, m[0]) {
				continue // part of a word, e.g. an e-mail address
			}
			// Trailing punctuation ("@alice." at the end of a sentence) is not part of the name.
			end = m[0] + 1 + len(strings.TrimRight(line[m[18]:m[19]], "._-"))
			if end < len(line) && line[end] == '/' {
				continue // a package scope such as @scope/pkg
			}
			name := line[m[0]+1 : end]
			element := mentionFromName(name, resolve)
			if element == nil {
				if unresolved != nil {
					*unresolved = append(*unresolved, "@"+name)
				}
				continue
			}
			produced = append(produced, element)
		}
		if m[0] > last {
			elements = append(elements, map[string]any{"type": "text", "text": line[last:m[0]]})
		}
		elements = append(elements, produced...)
		last = end
	}
	if last < len(line) {
		elements = append(elements, map[string]any{"type": "text", "text": line[last:]})
	}
	return elements
}

var bulletPattern = regexp.MustCompile(`^(\s*)[-*•]\s+(.*)$`)

// markdownToRichText converts a small markdown subset (paragraphs, "- " bullets
// with two-space indents, **bold**, `code`, ```fenced code```, [text](url)) and
// Slack mentions (<@U…>, <!subteam^S…>, <#C…>, <!here>, bare @name) to one
// rich_text block. It also returns the bare @names that resolve did not
// recognize; text inside code is never read as a mention.
func markdownToRichText(markdown string, resolve mentionResolver) ([]map[string]any, []string) {
	var unresolved []string
	var blocks []map[string]any
	var section []map[string]any
	var list []map[string]any
	listIndent := -1

	appendText := func(text string) {
		if n := len(section); n > 0 {
			if prev, ok := section[n-1]["text"].(string); ok && section[n-1]["type"] == "text" && section[n-1]["style"] == nil {
				section[n-1]["text"] = prev + text
				return
			}
		}
		section = append(section, map[string]any{"type": "text", "text": text})
	}
	flushSection := func() {
		if len(section) == 0 {
			return
		}
		n := len(section) - 1
		if text, ok := section[n]["text"].(string); ok && section[n]["type"] == "text" {
			trimmed := strings.TrimRight(text, "\n")
			if trimmed == "" {
				section = section[:n]
			} else {
				section[n]["text"] = trimmed
			}
		}
		if len(section) > 0 {
			blocks = append(blocks, map[string]any{"type": "rich_text_section", "elements": section})
		}
		section = nil
	}
	flushList := func() {
		if len(list) > 0 {
			blocks = append(blocks, map[string]any{"type": "rich_text_list", "style": "bullet", "indent": listIndent, "elements": list})
		}
		list = nil
		listIndent = -1
	}

	var fence []string
	inFence := false
	flushFence := func() {
		if text := strings.Join(fence, "\n"); strings.TrimSpace(text) != "" {
			blocks = append(blocks, map[string]any{"type": "rich_text_preformatted", "elements": []map[string]any{{"type": "text", "text": text}}})
		}
		fence = nil
	}

	for _, line := range strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n") {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "```") {
			if inFence {
				flushFence()
				inFence = false
				continue
			}
			flushList()
			flushSection()
			if inner := strings.TrimPrefix(trimmed, "```"); len(inner) > 3 && strings.HasSuffix(inner, "```") {
				fence = []string{strings.TrimSuffix(inner, "```")} // ```one line```
				flushFence()
				continue
			}
			inFence = true // the rest of the opening line is a language tag
			continue
		}
		if inFence {
			fence = append(fence, line)
			continue
		}
		if m := bulletPattern.FindStringSubmatch(line); m != nil {
			flushSection()
			indent := len(strings.ReplaceAll(m[1], "\t", "  ")) / 2
			if indent != listIndent {
				flushList()
				listIndent = indent
			}
			list = append(list, map[string]any{"type": "rich_text_section", "elements": inlineElements(m[2], resolve, &unresolved)})
			continue
		}
		if strings.TrimSpace(line) == "" {
			if len(list) > 0 {
				flushList()
				continue
			}
			if len(section) > 0 {
				appendText("\n")
			}
			continue
		}
		flushList()
		if len(section) > 0 {
			appendText("\n")
		}
		for _, element := range inlineElements(line, resolve, &unresolved) {
			if element["type"] == "text" && element["style"] == nil {
				appendText(element["text"].(string))
			} else {
				section = append(section, element)
			}
		}
	}
	flushList()
	flushSection()
	flushFence() // an unclosed fence still keeps its text
	return []map[string]any{{"type": "rich_text", "elements": blocks}}, unresolved
}

func richTextPreview(blocks any, limit int) string {
	var b strings.Builder
	var walk func(any)
	walk = func(node any) {
		switch v := node.(type) {
		case []any:
			for _, item := range v {
				walk(item)
			}
		case map[string]any:
			if text, ok := v["text"].(string); ok && (v["type"] == "text" || v["type"] == "link") {
				b.WriteString(text)
			}
			// Mentions show as Slack's own markup so a caller can check them.
			switch v["type"] {
			case "user":
				fmt.Fprintf(&b, "<@%v>", v["user_id"])
			case "usergroup":
				fmt.Fprintf(&b, "<!subteam^%v>", v["usergroup_id"])
			case "channel":
				fmt.Fprintf(&b, "<#%v>", v["channel_id"])
			case "broadcast":
				fmt.Fprintf(&b, "<!%v>", v["range"])
			}
			if elements, ok := v["elements"]; ok {
				walk(elements)
				if v["type"] == "rich_text_section" || v["type"] == "rich_text_preformatted" {
					b.WriteString(" ")
				}
			}
		}
	}
	walk(blocks)
	preview := strings.Join(strings.Fields(b.String()), " ")
	if len([]rune(preview)) > limit {
		preview = string([]rune(preview)[:limit]) + "…"
	}
	return preview
}

// ---------- tool handlers ----------

func draftsToolConfig() (string, error) {
	config := os.Getenv("SLACK_MCP_DRAFTS_TOOL")
	if config == "" {
		for _, name := range strings.Split(os.Getenv("SLACK_MCP_ENABLED_TOOLS"), ",") {
			if strings.HasPrefix(strings.TrimSpace(name), "drafts_") {
				return "true", nil
			}
		}
		return "", errors.New("draft tools are disabled; set SLACK_MCP_DRAFTS_TOOL to true or to a comma-separated channel allowlist")
	}
	return config, nil
}

func splitList(value string) []string {
	var out []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// DraftsCreateHandler saves an unsent draft (text plus optional private file
// uploads) for the signed-in user. Nothing is posted.
func (ch *ConversationsHandler) DraftsCreateHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	config, err := draftsToolConfig()
	if err != nil {
		return nil, err
	}
	channel := strings.TrimSpace(request.GetString("channel_id", ""))
	if channel == "" {
		return nil, errors.New("channel_id is required")
	}
	if channel, err = ch.resolveChannelID(ctx, channel); err != nil {
		return nil, err
	}
	if !isChannelAllowedForConfig(channel, config) {
		return nil, fmt.Errorf("drafts_create is not allowed for channel %q by SLACK_MCP_DRAFTS_TOOL", channel)
	}
	text := request.GetString("text", "")
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("text is required")
	}
	threadTS := strings.TrimSpace(request.GetString("thread_ts", ""))
	if threadTS != "" && !strings.Contains(threadTS, ".") {
		return nil, errors.New("thread_ts must be a valid timestamp in format 1234567890.123456")
	}
	paths := splitList(request.GetString("file_paths", ""))
	if len(paths) > 0 && !draftFileUploadsEnabled() {
		return nil, errors.New("file_paths is disabled: uploading local files needs SLACK_MCP_DRAFTS_FILE_UPLOAD=true on the server; nothing was saved")
	}
	mentions := ch.newDraftMentions(ctx)
	blocks, unresolved := markdownToRichText(text, mentions.resolve)
	if len(unresolved) > 0 {
		var uniqueUnresolved []string
		for _, tag := range unresolved {
			if !slices.Contains(uniqueUnresolved, tag) {
				uniqueUnresolved = append(uniqueUnresolved, tag)
			}
		}
		names := strings.Join(uniqueUnresolved, ", ")
		if len(mentions.ambiguous) > 0 {
			return nil, fmt.Errorf("mentions %s match more than one user: use <@U…> for the person you mean (users_search shows their IDs). Unresolved: %s; nothing was saved", strings.Join(mentions.ambiguous, ", "), names)
		}
		if ready, _ := ch.apiProvider.IsReady(); !ready {
			return nil, fmt.Errorf("could not check mentions %s: the Slack user cache is still loading. Retry in a few seconds or use <@U…>; nothing was saved", names)
		}
		if mentions.groupsErr != nil {
			return nil, fmt.Errorf("could not check mentions %s: user groups lookup failed (%v). Use <@U…> or <!subteam^S…>; nothing was saved", names, mentions.groupsErr)
		}
		return nil, fmt.Errorf("unknown mentions: %s. Use <@U…> or <!subteam^S…>, the exact Slack username, put non-mention @ text in `code`, or drop the @; nothing was saved", names)
	}

	// Each message box (a channel, or one thread) holds at most one attached
	// draft; Slack answers attached_draft_exists for a second one. That draft
	// may be text the user is typing, so it is never overwritten unless
	// replace_draft_id names it: the new draft goes to Drafts & sent instead.
	replaceID := strings.TrimSpace(request.GetString("replace_draft_id", ""))
	existing, err := listActiveDrafts(ctx)
	if err != nil {
		return nil, err
	}
	var replace map[string]any
	messageBoxTaken := false
	for _, draft := range existing {
		channelID, draftThread := draftDestination(draft)
		if channelID != channel {
			continue
		}
		if replaceID != "" && draft["id"] == replaceID {
			if draftThread != threadTS {
				return nil, fmt.Errorf("replace_draft_id %q belongs to a different thread of channel %s; nothing was changed", replaceID, channel)
			}
			replace = draft
			continue
		}
		if draftThread == threadTS && isAttachedDraft(draft) {
			messageBoxTaken = true
		}
	}
	if replaceID != "" && replace == nil {
		return nil, fmt.Errorf("replace_draft_id %q is not an unsent draft in channel %s", replaceID, channel)
	}

	fileIDs := splitList(request.GetString("file_ids", ""))
	type uploaded struct {
		ID   string `json:"file_id"`
		Name string `json:"filename"`
		Size int    `json:"size"`
	}
	var uploads []uploaded
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return nil, fmt.Errorf("file path %q must be absolute", path)
		}
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("file %q: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("file %q is not a regular file", path)
		}
		if info.Size() == 0 || info.Size() > maxFileSizeBytes {
			return nil, fmt.Errorf("file %q must be between 1 byte and %d bytes", path, maxFileSizeBytes)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading %q: %w", path, err)
		}
		name := filepath.Base(path)
		fileID, err := uploadFilePrivately(ctx, name, content)
		if err != nil {
			return nil, fmt.Errorf("uploading %q: %w", name, err)
		}
		uploads = append(uploads, uploaded{ID: fileID, Name: name, Size: len(content)})
		fileIDs = append(fileIDs, fileID)
	}

	// Check every attachment before touching the existing draft, so a failed
	// create never leaves the channel without its draft.
	for _, id := range fileIDs {
		if _, err := sessionAPICall(ctx, "files.info", url.Values{"file": {id}}); err != nil {
			return nil, fmt.Errorf("file %s is not available (%v); nothing was changed", id, err)
		}
	}

	if replace != nil {
		if err := deleteDraft(ctx, replaceID); err != nil {
			return nil, fmt.Errorf("replacing draft %s: %w (uploaded file IDs, reusable via file_ids: %s)", replaceID, err, strings.Join(fileIDs, ","))
		}
	}

	destination := map[string]any{"channel_id": channel}
	if threadTS != "" {
		destination["thread_ts"] = threadTS
		destination["broadcast"] = request.GetBool("broadcast", false)
	}
	blocksJSON, _ := json.Marshal(blocks)
	if fileIDs == nil {
		fileIDs = []string{}
	}
	fileIDsJSON, _ := json.Marshal(fileIDs)
	destinationsJSON, _ := json.Marshal([]map[string]any{destination})

	create := func(inMessageBox bool) (map[string]any, error) {
		return sessionAPICall(ctx, "drafts.create", url.Values{
			"client_msg_id":    {uuid.NewString()},
			"blocks":           {string(blocksJSON)},
			"file_ids":         {string(fileIDsJSON)},
			"destinations":     {string(destinationsJSON)},
			"is_from_composer": {strconv.FormatBool(!inMessageBox)},
			"date_scheduled":   {"0"},
		})
	}
	inMessageBox := !messageBoxTaken
	result, err := create(inMessageBox)
	if err != nil && inMessageBox && strings.Contains(err.Error(), "attached_draft_exists") {
		// The user started typing there after drafts.list ran.
		inMessageBox = false
		result, err = create(false)
	}
	if err != nil {
		ch.logger.Error("drafts.create failed", zap.String("channel", channel), zap.Error(err))
		if len(fileIDs) > 0 {
			return nil, fmt.Errorf("%w (file IDs, reusable via file_ids: %s)", err, strings.Join(fileIDs, ","))
		}
		return nil, err
	}
	draft, _ := result["draft"].(map[string]any)
	status := "Saved as an unsent draft in the conversation's message box (also listed in Drafts & sent). Nothing was posted; the user reviews and sends it."
	if !inMessageBox {
		status = "The conversation's message box already holds an unsent draft (possibly text the user is typing), so it was left untouched and this draft was saved to Drafts & sent only. Nothing was posted."
	}
	permalink, webURL := ch.draftLinks(channel, threadTS)
	out, err := json.Marshal(map[string]any{
		"replaced_draft": replaceID,
		"draft_id":       draft["id"],
		"channel_id":     channel,
		"thread_ts":      threadTS,
		"in_message_box": inMessageBox,
		"permalink":      permalink,
		"web_url":        webURL,
		"file_ids":       fileIDs,
		"uploaded_files": uploads,
		"preview":        richTextPreview(draft["blocks"], 160),
		"status":         status,
	})
	if err != nil {
		return nil, err
	}
	return mcp.NewToolResultText(string(out)), nil
}

func listActiveDrafts(ctx context.Context) ([]map[string]any, error) {
	result, err := sessionAPICall(ctx, "drafts.list", url.Values{"is_active": {"true"}})
	if err != nil {
		return nil, err
	}
	items, _ := result["drafts"].([]any)
	var drafts []map[string]any
	for _, item := range items {
		draft, _ := item.(map[string]any)
		if draft == nil || draft["is_sent"] == true || draft["is_deleted"] == true {
			continue
		}
		drafts = append(drafts, draft)
	}
	return drafts, nil
}

// isAttachedDraft reports whether the draft sits in a message box. Drafts
// saved with "Save as draft" or scheduled ones come from the composer
// (is_from_composer=true) and only appear in Drafts & sent.
func isAttachedDraft(draft map[string]any) bool {
	fromComposer, _ := draft["is_from_composer"].(bool)
	return !fromComposer
}

// draftLinks returns the conversation's permalink and the matching web client
// URL, which opens the thread panel directly. Both are empty when the
// workspace URL is unknown.
func (ch *ConversationsHandler) draftLinks(channel, threadTS string) (permalink, webURL string) {
	auth, err := ch.apiProvider.Slack().AuthTest()
	if err != nil || auth == nil || auth.URL == "" {
		return "", ""
	}
	permalink = strings.TrimSuffix(auth.URL, "/") + "/archives/" + channel
	webURL = "https://app.slack.com/client/" + auth.TeamID + "/" + channel
	if threadTS != "" {
		permalink += "/p" + strings.Replace(threadTS, ".", "", 1)
		webURL += "/thread/" + channel + "-" + threadTS
	}
	return permalink, webURL
}

func draftDestination(draft map[string]any) (channelID, threadTS string) {
	destinations, _ := draft["destinations"].([]any)
	if len(destinations) > 0 {
		if dest, ok := destinations[0].(map[string]any); ok {
			channelID, _ = dest["channel_id"].(string)
			threadTS, _ = dest["thread_ts"].(string)
		}
	}
	return channelID, threadTS
}

func deleteDraft(ctx context.Context, draftID string) error {
	// Slack rejects deletes whose client timestamp is older than the draft's
	// last update (draft_has_conflict), so send the current time.
	now := strconv.FormatFloat(float64(time.Now().UnixMicro())/1e6, 'f', 6, 64)
	_, err := sessionAPICall(ctx, "drafts.delete", url.Values{
		"draft_id":               {draftID},
		"client_last_updated_ts": {now},
	})
	return err
}

// DraftsListHandler lists the signed-in user's unsent drafts.
func (ch *ConversationsHandler) DraftsListHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if _, err := draftsToolConfig(); err != nil {
		return nil, err
	}
	filter := strings.TrimSpace(request.GetString("channel_id", ""))
	if filter != "" {
		var err error
		if filter, err = ch.resolveChannelID(ctx, filter); err != nil {
			return nil, err
		}
	}
	drafts, err := listActiveDrafts(ctx)
	if err != nil {
		return nil, err
	}
	rows := []map[string]any{}
	for _, draft := range drafts {
		channelID, threadTS := draftDestination(draft)
		if filter != "" && channelID != filter {
			continue
		}
		updated := ""
		if ts, ok := draft["last_updated_ts"].(string); ok {
			if secs, err := strconv.ParseFloat(ts, 64); err == nil {
				updated = time.Unix(int64(secs), 0).UTC().Format(time.RFC3339)
			}
		}
		rows = append(rows, map[string]any{
			"draft_id":       draft["id"],
			"channel_id":     channelID,
			"thread_ts":      threadTS,
			"in_message_box": isAttachedDraft(draft),
			"preview":        richTextPreview(draft["blocks"], 160),
			"file_ids":       draft["file_ids"],
			"last_updated":   updated,
		})
	}
	out, err := json.Marshal(map[string]any{"drafts": rows, "count": len(rows)})
	if err != nil {
		return nil, err
	}
	return mcp.NewToolResultText(string(out)), nil
}

// DraftsDeleteHandler deletes one unsent draft. Files attached to it are kept.
func (ch *ConversationsHandler) DraftsDeleteHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	config, err := draftsToolConfig()
	if err != nil {
		return nil, err
	}
	draftID := strings.TrimSpace(request.GetString("draft_id", ""))
	if !strings.HasPrefix(draftID, "Dr") {
		return nil, errors.New("draft_id is required (from drafts_list)")
	}
	// The channel allowlist applies to deletes as well as creates.
	drafts, err := listActiveDrafts(ctx)
	if err != nil {
		return nil, err
	}
	channel := ""
	for _, draft := range drafts {
		if draft["id"] == draftID {
			channel, _ = draftDestination(draft)
			break
		}
	}
	if channel == "" {
		return nil, fmt.Errorf("draft_id %q is not an unsent draft", draftID)
	}
	if !isChannelAllowedForConfig(channel, config) {
		return nil, fmt.Errorf("drafts_delete is not allowed for channel %q by SLACK_MCP_DRAFTS_TOOL", channel)
	}
	if err := deleteDraft(ctx, draftID); err != nil {
		return nil, err
	}
	out, _ := json.Marshal(map[string]any{"draft_id": draftID, "deleted": true})
	return mcp.NewToolResultText(string(out)), nil
}
