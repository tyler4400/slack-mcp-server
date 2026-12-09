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
	_ = exec.CommandContext(ctx, command, code).Run()
}

// CheckResponse looks at the start of a Slack Web API response for an
// authentication error and reports it. The body stays readable for the caller.
func CheckResponse(resp *http.Response) {
	if resp == nil || resp.Body == nil || resp.Request == nil || !strings.Contains(resp.Request.URL.Path, "/api/") {
		return
	}
	// Error replies are tiny ({"ok":false,"error":"invalid_auth"}), so the
	// first bytes are enough and large successful payloads are not buffered.
	head := make([]byte, 256)
	n, _ := io.ReadFull(resp.Body, head)
	head = head[:n]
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

// reset clears the rate limit; tests use it.
func reset() {
	mu.Lock()
	lastRun = time.Time{}
	mu.Unlock()
}
