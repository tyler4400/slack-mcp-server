package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
)

func TestUnitHTTPGuard(t *testing.T) {
	t.Setenv("SLACK_MCP_API_KEY", "k1")
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	guard := HTTPGuard(ok, "127.0.0.1", zap.NewNop())

	status := func(host, authorization string) int {
		req := httptest.NewRequest(http.MethodPost, "http://"+host+"/mcp", nil)
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, req)
		return rec.Code
	}

	assert.Equal(t, http.StatusTeapot, status("127.0.0.1:13080", "Bearer k1"))
	assert.Equal(t, http.StatusTeapot, status("localhost:13080", "Bearer k1"))
	assert.Equal(t, http.StatusTeapot, status("[::1]:13080", "Bearer k1"))
	assert.Equal(t, http.StatusUnauthorized, status("127.0.0.1:13080", ""), "initialize and tools/list need the key too")
	assert.Equal(t, http.StatusUnauthorized, status("127.0.0.1:13080", "Bearer wrong"))
	assert.Equal(t, http.StatusForbidden, status("evil.example:13080", "Bearer k1"), "DNS rebinding")

	public := HTTPGuard(ok, "0.0.0.0", zap.NewNop())
	req := httptest.NewRequest(http.MethodPost, "http://server.lan/mcp", nil)
	req.Header.Set("Authorization", "Bearer k1")
	rec := httptest.NewRecorder()
	public.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusTeapot, rec.Code, "a non-loopback listener keeps any Host")
}
