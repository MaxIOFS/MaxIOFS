package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/idp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const microsoftWithoutTenant = `{"name":"Entra","type":"oauth2","status":"active","config":{"oauth2":{"preset":"microsoft",
	"client_id":"c","client_secret":"s","auth_url":"https://login.microsoftonline.com/common/oauth2/v2.0/authorize",
	"token_url":"https://login.microsoftonline.com/common/oauth2/v2.0/token"}}}`

// savedBefore is a Microsoft provider saved without its tenant, as one an
// installation upgraded from an earlier release keeps. Its sign-in does not
// answer: a session asked about is kept unless the provider ended it.
func savedBefore(t *testing.T, s *Server) *idp.IdentityProvider {
	t.Helper()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	t.Cleanup(down.Close)
	p := &idp.IdentityProvider{ID: "idp-entra-" + strings.ReplaceAll(t.Name(), "/", "-"), Name: "Entra", Type: idp.TypeOAuth2, Status: idp.StatusActive,
		Config: idp.ProviderConfig{OAuth2: &idp.OAuth2Config{Preset: "microsoft", ClientID: "c", UserInfoURL: down.URL + "/oidc/userinfo",
			AuthURL: down.URL + "/common/oauth2/v2.0/authorize", TokenURL: down.URL + "/common/oauth2/v2.0/token"}}}
	require.NoError(t, s.idpManager.Store().CreateProvider(p))
	t.Cleanup(func() { _ = s.idpManager.DeleteProvider(context.Background(), p.ID) })
	return p
}

// A Microsoft provider without its tenant lets any tenant of Microsoft sign
// in: it is not saved, and one saved before signs nobody in and ends the
// console sessions it opened.
func TestAMicrosoftProviderWithoutItsTenantIsRefused(t *testing.T) {
	s := getSharedServer()

	req := createAuthenticatedRequest("POST", "/api/v1/identity-providers", strings.NewReader(microsoftWithoutTenant), "", "admin-1", true)
	rr := httptest.NewRecorder()
	s.handleCreateIDP(rr, req)
	assert.Equal(t, http.StatusBadRequest, rr.Code, "created: %s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), "tenant")

	saved := savedBefore(t, s)
	req = httptest.NewRequest("GET", "/api/v1/auth/oauth/"+saved.ID+"/login", nil)
	req = mux.SetURLVars(req, map[string]string{"id": saved.ID})
	rr = httptest.NewRecorder()
	s.handleOAuthLogin(rr, req)
	assert.Equal(t, http.StatusFound, rr.Code)
	assert.Contains(t, rr.Header().Get("Location"), "error=provider_misconfigured", "not sent to Microsoft")

	user := &auth.User{ID: "u-entra", Username: "ana@empresa.com"}
	withRefresh := &auth.ConsoleSession{ID: "s1", Method: auth.SessionMethodOAuth, ProviderID: saved.ID, IdPRefreshToken: s.sealIdPToken("rt-1")}
	_, err := s.revalidateSession(context.Background(), user, withRefresh)
	assert.Error(t, err, "a session with a refresh token ends")
	withoutRefresh := &auth.ConsoleSession{ID: "s2", Method: auth.SessionMethodOAuth, ProviderID: saved.ID}
	_, err = s.revalidateSession(context.Background(), user, withoutRefresh)
	assert.Error(t, err, "a session without one ends too")

	req = createAuthenticatedRequest("PUT", "/api/v1/identity-providers/"+saved.ID, strings.NewReader(microsoftWithoutTenant), "", "admin-1", true)
	req = mux.SetURLVars(req, map[string]string{"id": saved.ID})
	rr = httptest.NewRecorder()
	s.handleUpdateIDP(rr, req)
	assert.Equal(t, http.StatusBadRequest, rr.Code, "updated: %s", rr.Body.String())
}

// A provider deleted or turned inactive ended every sign-in through it, also
// those it gave no refresh token.
func TestAProviderGoneEndsTheSessionsWithoutARefreshToken(t *testing.T) {
	s := getSharedServer()
	user := &auth.User{ID: "u-gone", Username: "ana@empresa.com"}

	inactive := &idp.IdentityProvider{Name: "Keycloak", Type: idp.TypeOAuth2, Status: idp.StatusInactive,
		Config: idp.ProviderConfig{OAuth2: &idp.OAuth2Config{Preset: "custom", ClientID: "c", AuthURL: "https://sso.example.com/auth", TokenURL: "https://sso.example.com/token"}}}
	require.NoError(t, s.idpManager.CreateProvider(context.Background(), inactive))
	t.Cleanup(func() { _ = s.idpManager.DeleteProvider(context.Background(), inactive.ID) })
	_, err := s.revalidateSession(context.Background(), user, &auth.ConsoleSession{ID: "s3", Method: auth.SessionMethodOAuth, ProviderID: inactive.ID})
	assert.Error(t, err, "inactive")

	_, err = s.revalidateSession(context.Background(), user, &auth.ConsoleSession{ID: "s4", Method: auth.SessionMethodOAuth, ProviderID: "idp-deleted"})
	assert.Error(t, err, "deleted")
}
