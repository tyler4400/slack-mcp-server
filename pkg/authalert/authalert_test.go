package authalert

import (
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// alertScript writes a script that appends its argument to a file, and points
// SLACK_MCP_AUTH_ALERT_COMMAND at it.
func alertScript(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "calls")
	script := filepath.Join(dir, "alert.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho \"$1\" >> '"+out+"'\n"), 0o755))
	t.Setenv("SLACK_MCP_AUTH_ALERT_COMMAND", script)
	reset()
	t.Cleanup(reset)
	return out
}

func calls(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Fields(string(data))
}

func slackResponse(path, body string) *http.Response {
	return &http.Response{
		Header:  http.Header{},
		Body:    io.NopCloser(strings.NewReader(body)),
		Request: &http.Request{URL: &url.URL{Scheme: "https", Host: "slack.com", Path: path}},
	}
}

func TestUnitCheckResponseReportsAuthErrorOnce(t *testing.T) {
	out := alertScript(t)
	body := `{"ok":false,"error":"invalid_auth"}`

	resp := slackResponse("/api/conversations.history", body)
	CheckResponse(resp)
	rest, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, body, string(rest), "the caller still reads the whole body")

	CheckResponse(slackResponse("/api/users.list", body))
	assert.Equal(t, []string{"invalid_auth"}, calls(t, out), "rate limited to one alert")
}

func TestUnitCheckResponseIgnoresOtherReplies(t *testing.T) {
	out := alertScript(t)
	long := `{"ok":true,"messages":[` + strings.Repeat(`{"text":"x"},`, 100) + `{"text":"invalid_auth"}]}`
	gzipped := slackResponse("/api/users.list", `{"ok":false,"error":"invalid_auth"}`)
	gzipped.Header.Set("Content-Encoding", "gzip")
	elsewhere := slackResponse("/api/x", `{"ok":false,"error":"invalid_auth"}`)
	elsewhere.Request.URL.Host = "example.com"
	for _, resp := range []*http.Response{
		slackResponse("/api/chat.postMessage", `{"ok":false,"error":"channel_not_found"}`),
		slackResponse("/api/conversations.history", long),
		gzipped,
		elsewhere,
	} {
		CheckResponse(resp)
		rest, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.NotEmpty(t, rest)
	}
	assert.Empty(t, calls(t, out))
}

func TestUnitReportWithoutCommand(t *testing.T) {
	t.Setenv("SLACK_MCP_AUTH_ALERT_COMMAND", "")
	reset()
	Report("invalid_auth") // must not panic or block
	assert.True(t, IsAuthError("token_revoked"))
	assert.False(t, IsAuthError("ratelimited"))
}

func TestUnitCheckResponseCoversEdgeAPI(t *testing.T) {
	out := alertScript(t)
	CheckResponse(slackResponse("/cache/T1/users/info", `{"ok":false,"error":"not_authed"}`))
	assert.Equal(t, []string{"not_authed"}, calls(t, out))
}

func TestUnitAlertCommandGetsNoSecrets(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "env")
	script := filepath.Join(dir, "alert.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nenv > '"+out+"'\n"), 0o755))
	t.Setenv("SLACK_MCP_AUTH_ALERT_COMMAND", script)
	t.Setenv("SLACK_MCP_XOXC_TOKEN", "xoxc-secret")
	t.Setenv("SLACK_MCP_API_KEY", "key-secret")
	reset()
	t.Cleanup(reset)

	Report("invalid_auth")
	env, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.NotContains(t, string(env), "secret")
	assert.Contains(t, string(env), "PATH=")
}
