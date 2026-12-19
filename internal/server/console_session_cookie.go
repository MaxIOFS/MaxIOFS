package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/maxiofs/maxiofs/internal/auth"
)

// The console asks with sessionCookieHeader, which another site cannot send, for its refresh token in an HttpOnly cookie.
const (
	sessionCookieHeader = "X-MaxIOFS-Session-Cookie"
	refreshCookieName   = "maxiofs_refresh"
)

func wantsSessionCookie(r *http.Request) bool { return r.Header.Get(sessionCookieHeader) != "" }

// refreshCookiePath limits the cookie to the console's /auth endpoints, under its base path.
func (s *Server) refreshCookiePath() string {
	return strings.TrimSuffix(extractBasePath(s.config.PublicConsoleURL), "/") + "/api/v1/auth"
}

// putRefreshToken puts token in body, or, for the console, in its cookie.
func (s *Server) putRefreshToken(w http.ResponseWriter, r *http.Request, body map[string]any, token string) {
	if !wantsSessionCookie(r) {
		body["refresh_token"] = token
		return
	}
	s.setRefreshCookie(w, r, token, time.Until(auth.ExpiresAt(token)))
}

func (s *Server) setRefreshCookie(w http.ResponseWriter, r *http.Request, token string, lifetime time.Duration) {
	maxAge := int(lifetime.Seconds())
	if maxAge <= 0 {
		token, maxAge = "", -1
	}
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: Secure follows the request's scheme
		Name:     refreshCookieName,
		Value:    token,
		Path:     s.refreshCookiePath(),
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) clearRefreshCookie(w http.ResponseWriter, r *http.Request) {
	s.setRefreshCookie(w, r, "", 0)
}

// relayWithCookie relays another node's sign-in answer to the console, its refresh token moved to the cookie.
func (s *Server) relayWithCookie(w http.ResponseWriter, r *http.Request, resp *http.Response, wrapped bool) {
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			s.clearRefreshCookie(w, r)
		}
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return
	}
	var answer map[string]any
	if json.NewDecoder(resp.Body).Decode(&answer) != nil {
		s.writeError(w, "Another node of the cluster gave an unreadable answer", http.StatusBadGateway)
		return
	}
	body := answer
	if wrapped {
		body, _ = answer["data"].(map[string]any)
	}
	if token, ok := body["refresh_token"].(string); ok {
		delete(body, "refresh_token")
		s.putRefreshToken(w, r, body, token)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(answer) //nolint:errcheck
}

// refreshTokenOf is the refresh token r carries: in its body, or, from the console, in its cookie.
func refreshTokenOf(r *http.Request, inBody string) string {
	if inBody != "" || !wantsSessionCookie(r) {
		return inBody
	}
	if c, err := r.Cookie(refreshCookieName); err == nil {
		return c.Value
	}
	return ""
}
