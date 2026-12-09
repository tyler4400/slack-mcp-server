// Package authalert tells the user when Slack rejects the session token, so an
// expired browser session is noticed instead of every tool call failing quietly.
//
// When SLACK_MCP_AUTH_ALERT_COMMAND names an executable, Report runs it with the
// Slack error code as its only argument (for example a script that shows a
// desktop notification explaining how to refresh the token). It runs at most
// once per interval per process.
package authalert

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const minInterval = 30 * time.Minute

// authErrors are the Slack error codes that mean the token or cookie no longer works.
var authErrors = []string{"invalid_auth", "not_authed", "token_revoked", "token_expired", "account_inactive"}

var (
	mu      sync.Mutex
	lastRun time.Time
)

// IsAuthError reports whether a Slack error code means the session is no longer valid.
func IsAuthError(code string) bool {
	for _, known := range authErrors {
		if code == known {
			return true
		}
	}
	return false
}

// Report runs the configured alert command for an authentication error. It
// waits for the command (up to 10 seconds) so the alert still goes out when the
// server is about to exit because the token was rejected at startup.
func Report(code string) {
	command := strings.TrimSpace(os.Getenv("SLACK_MCP_AUTH_ALERT_COMMAND"))
	if command == "" || !IsAuthError(code) {
		return
	}
	mu.Lock()
	if !lastRun.IsZero() && time.Since(lastRun) < minInterval {
		mu.Unlock()
		return
	}
	lastRun = time.Now()
	mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, command, code)
	cmd.Env = withoutSecrets(os.Environ())
	cmd.Stdout = os.Stderr // the server's stdout may carry the stdio protocol
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "authalert: %s %s: %v\n", command, code, err)
	}
}

// withoutSecrets drops the Slack session and API key from the alert command's
// environment; it only needs the error code.
func withoutSecrets(env []string) []string {
	kept := env[:0:0]
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "SLACK_MCP_XOXC_TOKEN", "SLACK_MCP_XOXD_TOKEN", "SLACK_MCP_XOXP_TOKEN", "SLACK_MCP_XOXB_TOKEN",
			"SLACK_MCP_API_KEY", "SLACK_MCP_SSE_API_KEY":
			continue
		}
		kept = append(kept, entry)
	}
	return kept
}

// CheckResponse looks at the start of a Slack API response (Web API and edge
// API) for an authentication error and reports it. The body stays readable
// for the caller, read errors included.
func CheckResponse(resp *http.Response) {
	if resp == nil || resp.Body == nil || resp.Request == nil || resp.Request.URL == nil {
		return
	}
	host := resp.Request.URL.Hostname()
	if host != "slack.com" && !strings.HasSuffix(host, ".slack.com") {
		return
	}
	if resp.Header.Get("Content-Encoding") != "" {
		return // still compressed: the transport did not decode it, so skip rather than misread
	}
	// Error replies are small ({"ok":false,"error":"invalid_auth"}), so the
	// first bytes are enough and large successful payloads are not buffered.
	head := make([]byte, 1024)
	n, err := io.ReadFull(resp.Body, head)
	head = head[:n]
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(head), errReader{err}), resp.Body}
		return
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}

	if !bytes.Contains(head, []byte(`"ok":false`)) {
		return
	}
	for _, code := range authErrors {
		if bytes.Contains(head, []byte(`"error":"`+code+`"`)) {
			Report(code)
			return
		}
	}
}

// errReader hands a read error back to the caller after the peeked bytes.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// reset clears the rate limit; tests use it.
func reset() {
	mu.Lock()
	lastRun = time.Time{}
	mu.Unlock()
}
