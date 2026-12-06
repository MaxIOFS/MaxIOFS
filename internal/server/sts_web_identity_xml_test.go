package server

// AssumeRoleWithWebIdentity on the AWS STS surface: which provider takes the
// token, and what each refusal answers.

import (
	"context"
	"database/sql"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/idp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// postSTSFormTo sends an STS query-protocol request to s's AWS surface,
// without a signature, as a federated action comes.
func postSTSFormTo(t *testing.T, s *Server, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "10.55.0.2:9999"
	rec := httptest.NewRecorder()
	s.handleAWSQueryRequest(rec, req)
	return rec
}

// webIdentityNode is an SSO node with STS federation turned on.
func webIdentityNode(t *testing.T) *ssoNode {
	t.Helper()
	n := newSSONode(t)
	require.NoError(t, n.server.settingsManager.Set("security.sts_federation_enabled", "true"))
	return n
}

// assumeWithWebIdentity asks n for credentials with token, with extra form
// fields.
func assumeWithWebIdentity(t *testing.T, n *ssoNode, token string, extra url.Values) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"Action": {"AssumeRoleWithWebIdentity"}, "Version": {"2011-06-15"}, "WebIdentityToken": {token}}
	for k, v := range extra {
		form[k] = v
	}
	return postSTSFormTo(t, n.server, form)
}

// The ID token of the one OAuth provider gets its user's temporary
// credentials.
func TestAssumeRoleWithWebIdentityGivesTheUsersCredentials(t *testing.T) {
	n := webIdentityNode(t)
	rec := assumeWithWebIdentity(t, n, n.issuer.idToken(t, nil), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp stsWebIdentityResponse
	require.NoError(t, xml.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, stsXMLNamespace, resp.Xmlns)
	assert.Equal(t, "alice@example.org", resp.Result.SubjectFromWebIdentityToken)
	assert.NotEmpty(t, resp.Result.Credentials.SecretAccessKey)
	assert.NotEmpty(t, resp.Result.Credentials.SessionToken)

	user, secret, err := n.server.authManager.ResolveSTSSessionSecret(context.Background(),
		resp.Result.Credentials.AccessKeyID, resp.Result.Credentials.SessionToken)
	require.NoError(t, err)
	assert.Equal(t, "alice@example.org", user.Username)
	assert.Equal(t, resp.Result.Credentials.SecretAccessKey, secret)
}

// ProviderId picks the provider among several; without it, one provider only
// is taken, and a name that is not an active OAuth provider is refused before
// the token is looked at.
func TestAssumeRoleWithWebIdentityNamesItsProvider(t *testing.T) {
	n := webIdentityNode(t)
	ctx := context.Background()
	token := n.issuer.idToken(t, nil)
	refused := func(name string, extra url.Values) {
		t.Helper()
		rec := assumeWithWebIdentity(t, n, token, extra)
		assert.Equal(t, http.StatusBadRequest, rec.Code, name)
		assert.Equal(t, "InvalidParameterValue", stsErrorCodeOf(t, rec.Body.String()), name)
	}

	rec := assumeWithWebIdentity(t, n, token, url.Values{"ProviderId": {n.provider}})
	assert.Equal(t, http.StatusOK, rec.Code, "the provider named")
	refused("a provider none has", url.Values{"ProviderId": {"idp-none"}})

	passwordDirectories["sts-xml-directory"] = &passwordDirectory{}
	directory := &idp.IdentityProvider{Name: "sts-xml-directory", Type: "password-directory", Status: idp.StatusActive}
	require.NoError(t, n.server.idpManager.CreateProvider(ctx, directory))
	refused("a provider that is not OAuth", url.Values{"ProviderId": {directory.ID}})

	u := n.issuer.server.URL
	second := &idp.IdentityProvider{Name: "Second", Type: idp.TypeOAuth2, Status: idp.StatusActive,
		Config: idp.ProviderConfig{OAuth2: &idp.OAuth2Config{Preset: "custom", ClientID: "other", ClientSecret: "secret",
			AuthURL: u + "/auth", TokenURL: u + "/token", RedirectURI: "http://localhost/callback"}}}
	require.NoError(t, n.server.idpManager.CreateProvider(ctx, second))
	refused("two providers, none named", nil)
	rec = assumeWithWebIdentity(t, n, token, url.Values{"ProviderId": {n.provider}})
	assert.Equal(t, http.StatusOK, rec.Code, "two providers, one named")
}

// Without an active OAuth provider a web identity is refused as a parameter.
func TestAssumeRoleWithWebIdentityWithoutAProvider(t *testing.T) {
	s := newClusterTestNode(t)
	require.NoError(t, s.settingsManager.Set("security.sts_federation_enabled", "true"))
	rec := postSTSFormTo(t, s, url.Values{"Action": {"AssumeRoleWithWebIdentity"}, "WebIdentityToken": {"tok"}})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "InvalidParameterValue", stsErrorCodeOf(t, rec.Body.String()))
	assert.Contains(t, rec.Body.String(), "no active OAuth identity provider")
}

// A token the provider did not give for this client is a rejected claim; a
// user it names who may not hold keys is denied; a provider that does not
// answer is unavailable, not a refusal of the user.
func TestAssumeRoleWithWebIdentityRefusals(t *testing.T) {
	n := webIdentityNode(t)
	ctx := context.Background()

	rec := assumeWithWebIdentity(t, n, n.issuer.idToken(t, map[string]any{"aud": "another-app"}), nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "IDPRejectedClaim", stsErrorCodeOf(t, rec.Body.String()))

	rec = assumeWithWebIdentity(t, n, n.issuer.idToken(t, nil), url.Values{"DurationSeconds": {"60"}})
	assert.Equal(t, http.StatusBadRequest, rec.Code, "a duration under 15 minutes")
	assert.Equal(t, "ValidationError", stsErrorCodeOf(t, rec.Body.String()))

	require.Equal(t, http.StatusOK, assumeWithWebIdentity(t, n, n.issuer.idToken(t, nil), nil).Code)
	alice := userNamed(t, n.server, "alice@example.org")
	require.NoError(t, n.server.authManager.LockAccount(ctx, alice.ID))
	rec = assumeWithWebIdentity(t, n, n.issuer.idToken(t, nil), nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "a locked account")
	assert.Equal(t, "AccessDenied", stsErrorCodeOf(t, rec.Body.String()))

	down := webIdentityNode(t)
	token := down.issuer.idToken(t, nil)
	down.issuer.server.Close()
	rec = assumeWithWebIdentity(t, down, token, nil)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Equal(t, "ServiceUnavailable", stsErrorCodeOf(t, rec.Body.String()))
}

// The sweep removes the sessions expired for more than an hour when it
// starts, and again at each run, which it reports as a task.
func TestTheSTSSessionSweepRemovesLongExpiredSessions(t *testing.T) {
	s := newClusterTestNode(t)
	ctx, cancel := context.WithCancel(context.Background())
	user := &auth.User{ID: "sweep-user", Username: "sweep-user", Status: auth.UserStatusActive, Roles: []string{auth.RoleAdmin}}
	require.NoError(t, s.authManager.CreateUser(ctx, user))
	issue := func(expiredFor int64) string {
		t.Helper()
		session, err := s.authManager.IssueSTSSession(ctx, user.ID, 900, "")
		require.NoError(t, err)
		expireSTSSession(t, s, session.TempAccessKeyID, expiredFor)
		return session.TempAccessKeyID
	}
	present := func(id string) bool {
		sessions, err := s.authManager.ListSTSSessions(ctx, user.ID)
		require.NoError(t, err)
		for _, sess := range sessions {
			if sess.TempAccessKeyID == id {
				return true
			}
		}
		return false
	}

	old := issue(2 * 3600)
	recent := issue(60)
	runs := make(chan string, 16)
	s.taskObserver = func(task string, _ time.Duration, _ bool) { runs <- task }
	done := make(chan struct{})
	go func() { s.startSTSSessionSweep(ctx, 20*time.Millisecond); close(done) }()

	assert.Eventually(t, func() bool { return !present(old) }, 5*time.Second, 10*time.Millisecond, "swept when it starts")
	later := issue(2 * 3600)
	assert.Eventually(t, func() bool { return !present(later) }, 5*time.Second, 10*time.Millisecond, "swept at a run")
	assert.Equal(t, "sts_session_sweep", <-runs)
	assert.True(t, present(recent), "expired for less than an hour: kept")

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep did not stop with its context")
	}
}

// expireSTSSession makes the session expired for seconds, as time passing
// would.
func expireSTSSession(t *testing.T, s *Server, tempAccessKeyID string, seconds int64) {
	t.Helper()
	db := s.authManager.GetDB().(*sql.DB)
	_, err := db.Exec(`UPDATE sts_sessions SET expires_at = ? WHERE temp_access_key_id = ?`, time.Now().Unix()-seconds, tempAccessKeyID)
	require.NoError(t, err)
}
