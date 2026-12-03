package server

import (
	"context"
	"crypto/subtle"
	"net"
	"net/http"
	"net/url"
	"strings"
)

type ctxKey int

const operatorKey ctxKey = 1

// Operator is the fixed local identity attached to REST requests. The MCP endpoint never gets it.
type Operator struct {
	ID string
}

func OperatorFrom(ctx context.Context) (Operator, bool) {
	op, ok := ctx.Value(operatorKey).(Operator)
	return op, ok
}

var loopbackHosts = map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}

func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return strings.ToLower(h)
	}
	return strings.ToLower(strings.Trim(hostport, "[]"))
}

// requestChecks guards every route. It rejects a Host that is not a loopback name (defeating DNS
// rebinding), an Origin that does not match the Host, and any fetch the browser marks
// cross-site. These checks are the whole of REST security: there are no credentials.
func requestChecks(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHosts[hostOnly(r.Host)] {
			writeError(w, http.StatusForbidden, "host not allowed")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
				writeError(w, http.StatusForbidden, "origin does not match host")
				return
			}
		}
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			writeError(w, http.StatusForbidden, "cross-site requests are not allowed")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// withOperator attaches the local operator identity. Mounted on REST routes only.
func withOperator(id string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), operatorKey, Operator{ID: id})))
	})
}

// MCPKeyHeader carries the API key for the Model Context Protocol endpoint.
const MCPKeyHeader = "X-Daftpunk-Api-Key"

// requireMCPKey authenticates the tool endpoint on its own terms. It deliberately does not
// attach the operator identity: tool callers never act as the operator.
func requireMCPKey(key string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get(MCPKeyHeader)
		if key == "" || subtle.ConstantTimeCompare([]byte(got), []byte(key)) != 1 {
			writeError(w, http.StatusUnauthorized, "missing or wrong "+MCPKeyHeader)
			return
		}
		next.ServeHTTP(w, r)
	})
}
