package auth

import (
	"crypto/subtle"
	"net"
	"net/http"
	"os"
	"strings"

	"go.uber.org/zap"
)

// HTTPGuard protects the HTTP transport before any MCP message is handled.
// With SLACK_MCP_API_KEY set, every request needs "Authorization: Bearer
// <key>" (the tool middleware alone leaves initialize, tools/list and
// resources/list open). When the server listens on a loopback address, the
// Host header must name a loopback host too, which stops DNS rebinding from a
// web page.
func HTTPGuard(next http.Handler, listenHost string, logger *zap.Logger) http.Handler {
	key := os.Getenv("SLACK_MCP_API_KEY")
	loopbackOnly := isLoopback(listenHost)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if loopbackOnly && !isLoopback(hostOnly(r.Host)) {
			logger.Warn("Rejected request with a non-loopback Host header", zap.String("host", r.Host))
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if key != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(key), []byte(got)) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func hostOnly(hostport string) string {
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return host
	}
	return strings.Trim(hostport, "[]")
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
