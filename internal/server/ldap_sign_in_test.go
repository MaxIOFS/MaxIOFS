package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/maxiofs/maxiofs/internal/idp"
	"github.com/maxiofs/maxiofs/internal/idp/ldap/ldaptest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	acmeReaderDN = "cn=reader,dc=acme,dc=test"
	acmeAnnDN    = "uid=ann,ou=people,dc=acme,dc=test"
)

// ldapNode is a node with an LDAP provider on a test directory, and Ann, a
// user of it linked to her entry, who may manage her own keys.
func ldapNode(t *testing.T) (*Server, *ldaptest.Server, string) {
	t.Helper()
	s := newClusterTestNodeWith(t, func(cfg *config.Config) { cfg.Audit.Enable = true })
	ctx := context.Background()
	directory := ldaptest.Start(t, ldaptest.Options{Entries: []ldaptest.Entry{
		{DN: acmeReaderDN, Password: "reader-pass", Attrs: map[string][]string{"objectClass": {"organizationalRole"}}},
		{DN: acmeAnnDN, Password: "ann-pass", Attrs: map[string][]string{
			"objectClass": {"person"}, "uid": {"ann"}, "mail": {"ann@acme.test"}, "displayName": {"Ann Smith"}}},
		{DN: "uid=eve,ou=people,dc=acme,dc=test", Password: "eve-pass", Attrs: map[string][]string{
			"objectClass": {"person"}, "uid": {"eve"}, "mail": {"eve@acme.test"}}},
	}})
	provider := &idp.IdentityProvider{Name: "acme", Type: idp.TypeLDAP, Status: idp.StatusActive, CreatedBy: "admin",
		Config: idp.ProviderConfig{LDAP: &idp.LDAPConfig{
			Host: directory.Host, Port: directory.Port, Security: ldaptest.ModeNone,
			BindDN: acmeReaderDN, BindPassword: "reader-pass", BaseDN: "dc=acme,dc=test",
			UserFilter: "(objectClass=person)", GroupFilter: "(objectClass=group)",
			AttrUsername: "uid", AttrEmail: "mail", AttrDisplayName: "displayName",
		}}}
	require.NoError(t, s.idpManager.CreateProvider(ctx, provider))
	now := time.Now().Unix()
	require.NoError(t, s.authManager.CreateUser(ctx, &auth.User{ID: "ann", Username: "ann", Email: "ann@acme.test",
		AuthProvider: "ldap:" + provider.ID, ExternalID: acmeAnnDN, Status: auth.UserStatusActive,
		Roles: []string{auth.RoleUser}, CreatedAt: now, UpdatedAt: now}))
	return s, directory, provider.ID
}

func failedSignIns(t *testing.T, s *Server, userID string) int {
	t.Helper()
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT COALESCE(failed_login_attempts, 0) FROM users WHERE id = ?`, userID).Scan(&n))
	return n
}

// A user of a directory signs in to the console with the directory's password.
// A wrong one counts as a failed sign-in; a directory down is no failed
// sign-in of the user, and says the directory is not there.
func TestADirectoryUserSignsInToTheConsole(t *testing.T) {
	s, directory, _ := ldapNode(t)
	signIn := func(password string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleLogin(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
			strings.NewReader(`{"username":"ann","password":"`+password+`"}`)))
		return rec
	}

	rec := signIn("ann-pass")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"token"`)
	assert.Equal(t, http.StatusUnauthorized, signIn("wrong").Code)
	assert.Equal(t, 1, failedSignIns(t, s, "ann"), "a wrong password counts")
	directory.Stop()
	rec = signIn("ann-pass")
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Contains(t, rec.Body.String(), "not available")
	assert.Equal(t, 1, failedSignIns(t, s, "ann"), "a directory down counts nothing against the user")
}

// A user of a directory exchanges the directory's password for temporary
// credentials, through the console's JSON endpoint and through AWS STS, once
// federation is on: a wrong password, a user not linked to the directory and
// a directory down give none.
func TestADirectoryUserGetsTemporaryCredentials(t *testing.T) {
	s, directory, providerID := ldapNode(t)
	viaJSON := func(username, password string) *httptest.ResponseRecorder {
		body, err := json.Marshal(map[string]any{"providerId": providerID, "username": username, "password": password})
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		s.handleSTSLDAPIdentity(rec, httptest.NewRequest(http.MethodPost, "/api/v1/sts/ldap-identity", strings.NewReader(string(body))))
		return rec
	}
	viaSTS := func(username, password string) *httptest.ResponseRecorder {
		form := url.Values{"Action": {"AssumeRoleWithLDAPIdentity"}, "Version": {"2011-06-15"},
			"LDAPUsername": {username}, "LDAPPassword": {password}}
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		s.handleAWSQueryRequest(rec, req)
		return rec
	}

	assert.Equal(t, http.StatusForbidden, viaJSON("ann", "ann-pass").Code, "federation off")
	assert.Equal(t, http.StatusForbidden, viaSTS("ann", "ann-pass").Code, "federation off")
	require.NoError(t, s.settingsManager.Set("security.sts_federation_enabled", "true"))

	rec := viaJSON("ann", "ann-pass")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "accessKeyId")
	rec = viaSTS("ann", "ann-pass")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "<AccessKeyId>")
	assert.Contains(t, rec.Body.String(), "<SessionToken>")

	assert.Equal(t, http.StatusForbidden, viaJSON("ann", "wrong").Code)
	assert.Equal(t, http.StatusForbidden, viaSTS("ann", "wrong").Code)
	assert.Equal(t, http.StatusForbidden, viaJSON("eve", "eve-pass").Code, "a directory user with no user here")
	assert.Equal(t, http.StatusForbidden, viaSTS("eve", "eve-pass").Code)
	directory.Stop()
	assert.Equal(t, http.StatusServiceUnavailable, viaJSON("ann", "ann-pass").Code)
	assert.Equal(t, http.StatusServiceUnavailable, viaSTS("ann", "ann-pass").Code)
}

// stsSurfaces are the two ways Ann asks for temporary credentials: the
// console's JSON endpoint and AWS STS, each with what else a case sends.
func stsSurfaces(t *testing.T, s *Server, providerID string) (func(map[string]any) *httptest.ResponseRecorder, func(url.Values) *httptest.ResponseRecorder) {
	viaJSON := func(extra map[string]any) *httptest.ResponseRecorder {
		body := map[string]any{"providerId": providerID, "username": "ann", "password": "ann-pass"}
		for k, v := range extra {
			body[k] = v
		}
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		s.handleSTSLDAPIdentity(rec, httptest.NewRequest(http.MethodPost, "/api/v1/sts/ldap-identity", strings.NewReader(string(raw))))
		return rec
	}
	viaSTS := func(extra url.Values) *httptest.ResponseRecorder {
		form := url.Values{"Action": {"AssumeRoleWithLDAPIdentity"}, "Version": {"2011-06-15"},
			"LDAPUsername": {"ann"}, "LDAPPassword": {"ann-pass"}}
		for k, v := range extra {
			form[k] = v
		}
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		s.handleAWSQueryRequest(rec, req)
		return rec
	}
	return viaJSON, viaSTS
}

// A session that cannot be issued is refused alike on both surfaces: a
// duration out of range, a session policy that cannot be enforced, and a user
// with as many sessions as one may hold.
func TestASessionRefusedIsRefusedAlikeOnBothSurfaces(t *testing.T) {
	s, _, providerID := ldapNode(t)
	require.NoError(t, s.settingsManager.Set("security.sts_federation_enabled", "true"))
	viaJSON, viaSTS := stsSurfaces(t, s, providerID)

	for _, tc := range []struct {
		name   string
		json   map[string]any
		sts    url.Values
		status int
		code   string
	}{
		{"a duration too short", map[string]any{"durationSeconds": 60}, url.Values{"DurationSeconds": {"60"}},
			http.StatusBadRequest, "ValidationError"},
		{"a policy that cannot be enforced", map[string]any{"sessionPolicy": json.RawMessage(`{"Statement":"nope"}`)},
			url.Values{"Policy": {`{"Statement":"nope"}`}}, http.StatusBadRequest, "MalformedPolicyDocument"},
	} {
		rec := viaJSON(tc.json)
		assert.Equal(t, tc.status, rec.Code, "%s, JSON: %s", tc.name, rec.Body.String())
		rec = viaSTS(tc.sts)
		assert.Equal(t, tc.status, rec.Code, "%s, STS: %s", tc.name, rec.Body.String())
		assert.Equal(t, tc.code, stsErrorCodeOf(t, rec.Body.String()), tc.name)
	}

	for i := 0; i < auth.STSMaxSessionsPerUser; i++ {
		_, err := s.authManager.IssueSTSSession(context.Background(), "ann", 0, "")
		require.NoError(t, err)
	}
	assert.Equal(t, http.StatusTooManyRequests, viaJSON(nil).Code, "as many sessions as a user may hold")
	rec := viaSTS(nil)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "Throttling", stsErrorCodeOf(t, rec.Body.String()))
}

// A session issued is audited with what issued it, on both surfaces.
func TestASessionIssuedIsAuditedWithWhatIssuedIt(t *testing.T) {
	s, _, providerID := ldapNode(t)
	require.NoError(t, s.settingsManager.Set("security.sts_federation_enabled", "true"))
	viaJSON, viaSTS := stsSurfaces(t, s, providerID)
	require.Equal(t, http.StatusOK, viaJSON(nil).Code)
	require.Equal(t, http.StatusOK, viaSTS(nil).Code)

	s.auditManager.Flush()
	logs, _, err := s.auditManager.GetLogs(context.Background(), &audit.AuditLogFilters{EventType: audit.EventTypeSTSFederationExchange})
	require.NoError(t, err)
	byMethod := map[string]*audit.AuditLog{}
	for _, log := range logs {
		byMethod[fmt.Sprint(log.Details["method"])] = log
	}
	require.Contains(t, byMethod, "ldap")
	require.Contains(t, byMethod, "aws-sts")
	for method, log := range byMethod {
		assert.Equal(t, "ann", log.UserID, method)
		assert.Equal(t, providerID, log.Details["provider_id"], method)
		assert.NotEmpty(t, log.Details["expires_at"], method)
		assert.NotEmpty(t, log.ResourceID, method)
	}
	assert.Equal(t, "AssumeRoleWithLDAPIdentity", byMethod["aws-sts"].Details["sts_action"])
}
