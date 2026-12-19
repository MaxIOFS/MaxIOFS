package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cookieConsole struct {
	router *mux.Router
}

func newCookieConsole(t *testing.T, consoleURL string) cookieConsole {
	server := newClusterTestNodeWith(t, func(c *config.Config) { c.PublicConsoleURL = consoleURL })
	router := mux.NewRouter()
	server.setupConsoleAPIRoutes(router)
	require.NoError(t, server.authManager.CreateUser(context.Background(), &auth.User{
		ID: "cora", Username: "cora", Password: "Secret123!", Status: auth.UserStatusActive, Roles: []string{"admin"}}))
	return cookieConsole{router: router}
}

// call sends a request as the console does when console is true; cookie and bearer are sent when set.
func (c cookieConsole) call(t *testing.T, method, path string, body any, console bool, cookie *http.Cookie, bearer string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	if body == nil {
		req = httptest.NewRequest(method, path, nil)
	}
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "198.51.100.62:4000"
	if console {
		req.Header.Set(sessionCookieHeader, "1")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rr := httptest.NewRecorder()
	c.router.ServeHTTP(rr, req)
	var answer map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &answer)
	if data, ok := answer["data"].(map[string]any); ok {
		answer = data
	}
	return rr, answer
}

func refreshCookieIn(rr *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rr.Result().Cookies() {
		if c.Name == refreshCookieName {
			return c
		}
	}
	return nil
}

var cora = map[string]string{"username": "cora", "password": "Secret123!"}

func TestTheConsoleKeepsItsRefreshTokenInAnHttpOnlyCookie(t *testing.T) {
	c := newCookieConsole(t, "https://maxiofs.example/ui")

	rr, signedIn := c.call(t, "POST", "/auth/login", cora, true, nil, "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.NotEmpty(t, signedIn["access_token"])
	assert.NotContains(t, signedIn, "refresh_token", "a script of the console never sees it")
	cookie := refreshCookieIn(rr)
	require.NotNil(t, cookie)
	assert.True(t, cookie.HttpOnly)
	assert.Equal(t, http.SameSiteStrictMode, cookie.SameSite)
	assert.Equal(t, "/ui/api/v1/auth", cookie.Path, "sent only to the console's /auth endpoints")
	assert.Greater(t, cookie.MaxAge, 0)

	rr, renewed := c.call(t, "POST", "/auth/refresh", nil, true, cookie, "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.NotEmpty(t, renewed["access_token"])
	assert.NotContains(t, renewed, "refresh_token")
	require.NotNil(t, refreshCookieIn(rr), "the renewal sets the cookie again")

	rr, _ = c.call(t, "POST", "/auth/refresh", nil, false, cookie, "")
	assert.Equal(t, http.StatusBadRequest, rr.Code, "without the console's header the cookie is not read: no CSRF")

	rr, _ = c.call(t, "POST", "/auth/logout", nil, true, cookie, renewed["access_token"].(string))
	require.Equal(t, http.StatusOK, rr.Code)
	require.NotNil(t, refreshCookieIn(rr))
	assert.Less(t, refreshCookieIn(rr).MaxAge, 0, "signing out deletes the cookie")

	rr, _ = c.call(t, "POST", "/auth/refresh", nil, true, cookie, "")
	assert.Equal(t, http.StatusUnauthorized, rr.Code, "the session it named was ended")
	require.NotNil(t, refreshCookieIn(rr))
	assert.Less(t, refreshCookieIn(rr).MaxAge, 0, "a cookie of an ended session is deleted")
}

func TestTheConsoleWithoutACookieIsNotSignedIn(t *testing.T) {
	c := newCookieConsole(t, "http://localhost:8081")
	rr, _ := c.call(t, "POST", "/auth/refresh", nil, true, nil, "")
	assert.Equal(t, http.StatusUnauthorized, rr.Code)
}

func TestAnAPIClientStillGetsItsRefreshTokenInTheBody(t *testing.T) {
	c := newCookieConsole(t, "http://localhost:8081")

	rr, signedIn := c.call(t, "POST", "/auth/login", cora, false, nil, "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.NotEmpty(t, signedIn["refresh_token"])
	assert.Nil(t, refreshCookieIn(rr))

	rr, renewed := c.call(t, "POST", "/auth/refresh", map[string]any{"refresh_token": signedIn["refresh_token"]}, false, nil, "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.NotEmpty(t, renewed["refresh_token"])
	assert.Nil(t, refreshCookieIn(rr))
}

// A console updated from one that kept the token in its storage hands it over once and gets the cookie.
func TestTheConsoleMovesAStoredRefreshTokenToTheCookie(t *testing.T) {
	c := newCookieConsole(t, "http://localhost:8081")
	_, signedIn := c.call(t, "POST", "/auth/login", cora, false, nil, "")

	rr, renewed := c.call(t, "POST", "/auth/refresh", map[string]any{"refresh_token": signedIn["refresh_token"]}, true, nil, "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.NotContains(t, renewed, "refresh_token")
	require.NotNil(t, refreshCookieIn(rr))
	assert.Equal(t, "/api/v1/auth", refreshCookieIn(rr).Path)
}

// Another node's answer reaches the console with its refresh token in the cookie, whatever its shape.
func TestAnotherNodesSignInAnswerReachesTheConsoleInTheCookie(t *testing.T) {
	server := newClusterTestNode(t)
	relay := func(status int, body string, wrapped bool) (*httptest.ResponseRecorder, string) {
		req := httptest.NewRequest("POST", "/auth/refresh", nil)
		req.Header.Set(sessionCookieHeader, "1")
		rr := httptest.NewRecorder()
		server.relayWithCookie(rr, req, &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body))}, wrapped)
		return rr, rr.Body.String()
	}

	rr, body := relay(http.StatusOK, `{"success":true,"data":{"access_token":"a","refresh_token":"r.r.r"}}`, true)
	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, body, `"access_token":"a"`)
	assert.NotContains(t, body, "refresh_token")
	assert.NotNil(t, refreshCookieIn(rr))

	rr, body = relay(http.StatusOK, `{"access_token":"a","refresh_token":"r.r.r"}`, false)
	assert.Equal(t, http.StatusOK, rr.Code)
	assert.NotContains(t, body, "refresh_token")
	assert.NotNil(t, refreshCookieIn(rr))

	rr, body = relay(http.StatusOK, `{"requires_2fa":true,"two_factor_token":"t"}`, false)
	assert.Contains(t, body, "two_factor_token")
	assert.Nil(t, refreshCookieIn(rr), "a second step has no session yet")

	rr, body = relay(http.StatusUnauthorized, `{"error":"Your session was ended. Sign in again."}`, true)
	assert.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.Contains(t, body, "session was ended")
	require.NotNil(t, refreshCookieIn(rr))
	assert.Less(t, refreshCookieIn(rr).MaxAge, 0)
}
