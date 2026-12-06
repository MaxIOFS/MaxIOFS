package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/idp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// through is n signing in through provider.
func (n *ssoNode) through(provider string) *ssoNode {
	other := *n
	other.provider = provider
	return &other
}

// addProvider adds to n an OIDC provider with an issuer of its own, which
// gives the same user as n's, of tenant and with mappings (group to role); it
// gives the provider's ID.
func (n *ssoNode) addProvider(t *testing.T, tenant string, mappings map[string]string) string {
	id, _ := n.addProviderOf(t, tenant, mappings)
	return id
}

// addProviderOf is addProvider that gives the provider's issuer too.
func (n *ssoNode) addProviderOf(t *testing.T, tenant string, mappings map[string]string) (string, *testIssuer) {
	t.Helper()
	ctx := context.Background()
	if tenant != "" {
		require.NoError(t, n.server.authManager.CreateTenant(ctx, &auth.Tenant{ID: tenant, Name: tenant, Status: "active"}))
	}
	issuer := startTestIssuer(t)
	u := issuer.server.URL
	provider := &idp.IdentityProvider{Name: "Other", Type: idp.TypeOAuth2, Status: idp.StatusActive, TenantID: tenant,
		Config: idp.ProviderConfig{OAuth2: &idp.OAuth2Config{Preset: "custom", ClientID: "maxiofs", ClientSecret: "secret",
			AuthURL: u + "/auth", TokenURL: u + "/token", UserInfoURL: u + "/userinfo", RedirectURI: "http://localhost/callback",
			Scopes: []string{"openid", "email"}, ClaimGroups: "groups", Issuer: u}}}
	require.NoError(t, n.server.idpManager.CreateProvider(ctx, provider))
	for group, role := range mappings {
		require.NoError(t, n.server.idpManager.CreateGroupMapping(ctx, &idp.GroupMapping{ProviderID: provider.ID, ExternalGroup: group, Role: role}))
	}
	return provider.ID, issuer
}

// An email is one user's, signed in by that user's provider only: another
// provider that gives the email signs nobody in, by the console or by STS.
func TestAnEmailSignsInThroughItsOwnProviderOnly(t *testing.T) {
	n := newSSONode(t)
	ctx := context.Background()
	_, failure := n.signIn(t)
	require.Empty(t, failure)

	other, otherIssuer := n.addProviderOf(t, "tenant-b", map[string]string{"admins": auth.RoleAdmin})
	tokens, failure := n.through(other).signIn(t)
	assert.Nil(t, tokens)
	assert.Equal(t, "email_conflict", failure)

	_, err := n.server.resolveWebIdentity(ctx, httptest.NewRequest("POST", "/", nil), other, otherIssuer.idToken(t, nil))
	var denied *federationDenied
	require.ErrorAs(t, err, &denied)
	assert.Equal(t, "email_conflict", denied.Error(), "refused for the email, not the token")

	alice, err := n.server.authManager.GetUserByUsername(ctx, "alice@example.org")
	require.NoError(t, err)
	assert.Equal(t, "oauth:"+n.provider, alice.AuthProvider)
	assert.Empty(t, alice.TenantID)
}

// An email the provider says it did not verify signs nobody in, by the console
// or by STS, and makes no user.
func TestAnUnverifiedEmailSignsNobodyIn(t *testing.T) {
	n := newSSONode(t)
	n.issuer.emailVerified.Store(false)
	_, failure := n.signIn(t)
	assert.Equal(t, "email_not_verified", failure)

	_, err := n.server.resolveWebIdentity(context.Background(), httptest.NewRequest("POST", "/", nil), n.provider, n.issuer.idToken(t, nil))
	var denied *federationDenied
	require.ErrorAs(t, err, &denied)
	assert.Equal(t, "the identity provider did not verify the email", denied.Error(), "the audit's reason")
	_, err = n.server.authManager.GetUserByUsername(context.Background(), "alice@example.org")
	assert.Error(t, err, "nobody is provisioned")
}

// A code the provider refuses, or a user it gives without an email, signs
// nobody in and makes no user.
func TestACallbackWithoutAUserSignsNobodyIn(t *testing.T) {
	n := newSSONode(t)
	n.issuer.refusesCodes.Store(true)
	_, failure := n.signIn(t)
	assert.Equal(t, "exchange_failed", failure)

	n.issuer.refusesCodes.Store(false)
	n.issuer.noEmail.Store(true)
	_, failure = n.signIn(t)
	assert.Equal(t, "missing_email", failure)
	_, err := n.server.authManager.GetUserByUsername(context.Background(), "alice@example.org")
	assert.Error(t, err, "nobody is provisioned")
}

// A console published under a path is where each refusal sends the browser
// back, the refusals made before the provider is asked included.
func TestACallbackRefusalReturnsToTheConsolesPath(t *testing.T) {
	n := newSSONode(t)
	n.server.config.PublicConsoleURL = "https://storage.example.org/console"
	location := func(query string, cookie bool) string {
		req := httptest.NewRequest("GET", "/auth/oauth/callback?"+query, nil)
		if cookie {
			req.AddCookie(&http.Cookie{Name: "oauth_state", Value: "csrf"})
		}
		return n.do(t, req).Header().Get("Location")
	}
	state := url.QueryEscape(n.provider + ":csrf")
	assert.Equal(t, "/console/login?error=oauth_denied", location("error=access_denied", false))
	assert.Equal(t, "/console/login?error=invalid_callback", location("state="+state, false))
	assert.Equal(t, "/console/login?error=invalid_state", location("code=c&state=nocolon", false))
	assert.Equal(t, "/console/login?error=csrf_failed", location("code=c&state="+state, false))
	n.issuer.refusesCodes.Store(true)
	assert.Equal(t, "/console/login?error=exchange_failed", location("code=c&state="+state, true))
}

// A user of the provider saved without an email takes the provider's at its
// sign-in.
func TestASignInGivesTheUserItsEmail(t *testing.T) {
	n := newSSONode(t)
	ctx := context.Background()
	require.NoError(t, n.server.authManager.CreateUser(ctx, &auth.User{ID: "alice", Username: "alice@example.org",
		Status: auth.UserStatusActive, Roles: []string{auth.RoleUser}, AuthProvider: "oauth:" + n.provider,
		ExternalID: "alice@example.org", CreatedAt: 1, UpdatedAt: 1}))
	tokens, failure := n.signIn(t)
	require.Empty(t, failure)
	require.NotNil(t, tokens)
	assert.Equal(t, "alice@example.org", storedUser(t, n.server, "alice").Email)
}

// A provider provisions a user with its own group mappings only.
func TestAProviderProvisionsWithItsOwnMappingsOnly(t *testing.T) {
	n := newSSONode(t)
	_, failure := n.through(n.addProvider(t, "tenant-b", nil)).signIn(t)
	assert.Equal(t, "not_in_authorized_group", failure)
	_, err := n.server.authManager.GetUserByUsername(context.Background(), "alice@example.org")
	assert.Error(t, err, "nobody is provisioned")
}

// A provider does not provision the email of a local user.
func TestALocalUsersEmailIsNotProvisioned(t *testing.T) {
	n := newSSONode(t)
	ctx := context.Background()
	require.NoError(t, n.server.authManager.CreateUser(ctx, &auth.User{ID: "alice", Username: "alice", Password: "Secret-pass-1", Email: "alice@example.org"}))
	_, failure := n.signIn(t)
	assert.Equal(t, "email_conflict", failure)
	_, err := n.server.authManager.GetUserByUsername(ctx, "alice@example.org")
	assert.Error(t, err, "nobody is provisioned")
}

// A tenant administrator reaches its own tenant's providers only, and a
// tenant's provider gives users of its tenant only.
func TestATenantAdministratorReachesItsTenantsProvidersOnly(t *testing.T) {
	server := getSharedServer()
	ctx := context.Background()
	for _, tenant := range []string{"tenant-iso-x", "tenant-iso-y"} {
		require.NoError(t, server.authManager.CreateTenant(ctx, &auth.Tenant{ID: tenant, Name: tenant, Status: "active"}))
	}
	providerOf := func(tenant string) (string, string) {
		provider := &idp.IdentityProvider{Name: "LDAP " + tenant, Type: idp.TypeLDAP, TenantID: tenant,
			Config: idp.ProviderConfig{LDAP: &idp.LDAPConfig{Host: "127.0.0.1", Port: 1, BaseDN: "dc=example,dc=org", Security: "none"}}}
		require.NoError(t, server.idpManager.CreateProvider(ctx, provider))
		t.Cleanup(func() { _ = server.idpManager.DeleteProvider(ctx, provider.ID) })
		mapping := &idp.GroupMapping{ProviderID: provider.ID, ExternalGroup: "cn=staff", Role: auth.RoleUser}
		require.NoError(t, server.idpManager.CreateGroupMapping(ctx, mapping))
		return provider.ID, mapping.ID
	}
	x, xMapping := providerOf("tenant-iso-x")
	parent := t
	y, _ := providerOf("tenant-iso-y")

	call := func(handler http.HandlerFunc, tenant, provider, mapping, body string) *httptest.ResponseRecorder {
		req := createAuthenticatedRequest("POST", "/", strings.NewReader(body), tenant, "admin-"+tenant, true)
		// The caller holds what an administrator of its tenant holds: what it
		// may give through a provider is held to that.
		caller, _ := auth.GetUserFromContext(req.Context())
		held, err := server.authManager.(interface {
			ResolvePolicySet(context.Context, *auth.User) (*auth.PolicySet, error)
		}).ResolvePolicySet(ctx, caller)
		require.NoError(t, err)
		req = req.WithContext(auth.WithPolicySet(req.Context(), held))
		req = mux.SetURLVars(req, map[string]string{"id": provider, "mapId": mapping})
		rr := httptest.NewRecorder()
		handler(rr, req)
		return rr
	}
	mappingBody := `{"externalGroup":"cn=other","role":"user"}`
	handlers := map[string]struct {
		handler http.HandlerFunc
		body    string
	}{
		"test connection":   {server.handleTestIDPConnection, ""},
		"search users":      {server.handleIDPSearchUsers, `{"query":"a"}`},
		"search groups":     {server.handleIDPSearchGroups, `{"query":"a"}`},
		"group members":     {server.handleIDPGroupMembers, `{"group_id":"cn=staff"}`},
		"import users":      {server.handleIDPImportUsers, `{"users":[{"external_id":"uid=iso","username":"iso-y"}]}`},
		"list mappings":     {server.handleListGroupMappings, ""},
		"create mapping":    {server.handleCreateGroupMapping, mappingBody},
		"update mapping":    {server.handleUpdateGroupMapping, mappingBody},
		"delete mapping":    {server.handleDeleteGroupMapping, ""},
		"sync mapping":      {server.handleSyncGroupMapping, ""},
		"sync all mappings": {server.handleSyncAllMappings, ""},
	}
	for name, h := range handlers {
		t.Run(name+" of another tenant's provider", func(t *testing.T) {
			assert.Equal(t, http.StatusForbidden, call(h.handler, "tenant-iso-y", x, xMapping, h.body).Code)
		})
	}
	for _, name := range []string{"update mapping", "delete mapping", "sync mapping"} {
		t.Run(name+" of another provider's mapping", func(t *testing.T) {
			h := handlers[name]
			assert.Equal(t, http.StatusNotFound, call(h.handler, "tenant-iso-y", y, xMapping, h.body).Code)
		})
	}
	stored, err := server.idpManager.GetGroupMapping(ctx, xMapping)
	require.NoError(t, err, "the mapping is still there")
	assert.Equal(t, "cn=staff", stored.ExternalGroup)
	_, err = server.authManager.GetUserByUsername(ctx, "iso-y")
	assert.Error(t, err, "nobody is imported")

	t.Run("an edited mapping of a tenant's provider maps into its tenant", func(t *testing.T) {
		rr := call(server.handleUpdateGroupMapping, "tenant-iso-x", x, xMapping, `{"externalGroup":"cn=staff","role":"user","tenantId":"tenant-iso-y"}`)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		edited, err := server.idpManager.GetGroupMapping(ctx, xMapping)
		require.NoError(t, err)
		assert.Equal(t, "tenant-iso-x", edited.TenantID)
	})

	t.Run("a mapping of a tenant's provider maps into its tenant", func(t *testing.T) {
		rr := call(server.handleCreateGroupMapping, "tenant-iso-x", x, "", `{"externalGroup":"cn=ops","role":"user","tenantId":"tenant-iso-y"}`)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		var resp struct{ Data idp.GroupMapping }
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		created, err := server.idpManager.GetGroupMapping(ctx, resp.Data.ID)
		require.NoError(t, err)
		assert.Equal(t, "tenant-iso-x", created.TenantID)
	})

	t.Run("an import from a tenant's provider goes into its tenant, with the email", func(t *testing.T) {
		rr := call(server.handleIDPImportUsers, "", x, "", `{"tenant_id":"tenant-iso-y","users":[{"external_id":"uid=iso-x,dc=example,dc=org","username":"iso-x","email":"iso-x@example.org"}]}`)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		imported, err := server.authManager.GetUserByUsername(ctx, "iso-x")
		require.NoError(t, err)
		parent.Cleanup(func() { _ = server.authManager.DeleteUser(ctx, imported.ID) })
		assert.Equal(t, "tenant-iso-x", imported.TenantID)
		assert.Equal(t, "iso-x@example.org", imported.Email)
	})

	t.Run("an import of an email another user has", func(t *testing.T) {
		rr := call(server.handleIDPImportUsers, "", x, "", `{"users":[{"external_id":"uid=iso-z,dc=example,dc=org","username":"iso-z","email":"ISO-X@example.org"}]}`)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Contains(t, rr.Body.String(), "belongs to another user")
		_, err := server.authManager.GetUserByUsername(ctx, "iso-z")
		assert.Error(t, err, "nobody is imported")
	})
}

// The console answers a user given an email another user has with a conflict.
func TestTheConsoleRefusesAnEmailAnotherUserHas(t *testing.T) {
	server := getSharedServer()
	ctx := context.Background()
	for _, user := range []*auth.User{
		{ID: "email-owner", Username: "email-owner", Password: "Secret-pass-1", Email: "owner@example.org"},
		{ID: "email-other", Username: "email-other", Password: "Secret-pass-1"},
	} {
		require.NoError(t, server.authManager.CreateUser(ctx, user))
		t.Cleanup(func() { _ = server.authManager.DeleteUser(ctx, user.ID) })
	}

	create := createAuthenticatedRequest("POST", "/api/v1/users",
		strings.NewReader(`{"username":"email-copy","password":"Secret-pass-1","email":"Owner@example.org"}`), "", "admin-1", true)
	rr := httptest.NewRecorder()
	server.handleCreateUser(rr, create)
	assert.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "belongs to another user")

	update := createAuthenticatedRequest("PUT", "/api/v1/users/email-other", strings.NewReader(`{"email":"owner@example.org"}`), "", "admin-1", true)
	update = mux.SetURLVars(update, map[string]string{"user": "email-other"})
	rr = httptest.NewRecorder()
	server.handleUpdateUser(rr, update)
	assert.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "belongs to another user")
}

// A sync of a tenant's provider gives users of its tenant only, even by a
// mapping that names another, and not an email another user has.
func TestASyncGivesUsersOfTheProvidersTenant(t *testing.T) {
	server := getSharedServer()
	ctx := context.Background()
	for _, tenant := range []string{"tenant-sync-x", "tenant-sync-y"} {
		require.NoError(t, server.authManager.CreateTenant(ctx, &auth.Tenant{ID: tenant, Name: tenant, Status: "active"}))
	}
	owner := &auth.User{ID: "sync-owner", Username: "sync-owner", Password: "Secret-pass-1", Email: "taken@example.org"}
	require.NoError(t, server.authManager.CreateUser(ctx, owner))
	t.Cleanup(func() { _ = server.authManager.DeleteUser(ctx, owner.ID) })
	for _, name := range []string{"sync-one", "sync-all"} {
		directoryOf(name).set(
			idp.ExternalUser{ExternalID: "uid=" + name, Username: name, Email: name + "@example.org", Groups: []string{"cn=staff"}},
			idp.ExternalUser{ExternalID: "uid=" + name + "-copy", Username: name + "-copy", Email: "TAKEN@example.org", Groups: []string{"cn=staff"}})
	}

	for name, handler := range map[string]http.HandlerFunc{
		"sync-one": server.handleSyncGroupMapping,
		"sync-all": server.handleSyncAllMappings,
	} {
		t.Run(name, func(t *testing.T) {
			provider := &idp.IdentityProvider{Name: name, Type: "member-directory", TenantID: "tenant-sync-x"}
			require.NoError(t, server.idpManager.CreateProvider(ctx, provider))
			t.Cleanup(func() { _ = server.idpManager.DeleteProvider(ctx, provider.ID) })
			mapping := &idp.GroupMapping{ProviderID: provider.ID, ExternalGroup: "cn=staff", Role: auth.RoleUser,
				TenantID: "tenant-sync-y", AutoSync: true}
			require.NoError(t, server.idpManager.CreateGroupMapping(ctx, mapping))

			req := createAuthenticatedRequest("POST", "/", nil, "", "admin-1", true)
			req = mux.SetURLVars(req, map[string]string{"id": provider.ID, "mapId": mapping.ID})
			rr := httptest.NewRecorder()
			handler(rr, req)
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

			synced, err := server.authManager.GetUserByUsername(ctx, name)
			require.NoError(t, err)
			t.Cleanup(func() { _ = server.authManager.DeleteUser(ctx, synced.ID) })
			assert.Equal(t, "tenant-sync-x", synced.TenantID)
			_, err = server.authManager.GetUserByUsername(ctx, name+"-copy")
			assert.Error(t, err, "the email belongs to another user")
		})
	}
}

// An edit keeps a tenant's provider in its tenant: a tenant administrator's,
// whatever tenant its body names or none, as the console sends it. A global
// administrator moves a provider, as the console lets it.
func TestAnEditedProviderStaysInItsTenant(t *testing.T) {
	server := getSharedServer()
	ctx := context.Background()
	for _, tenant := range []string{"tenant-edit-a", "tenant-edit-b"} {
		require.NoError(t, server.authManager.CreateTenant(ctx, &auth.Tenant{ID: tenant, Name: tenant, Status: "active"}))
	}
	provider := &idp.IdentityProvider{Name: "LDAP a", Type: idp.TypeLDAP, Status: idp.StatusActive, TenantID: "tenant-edit-a",
		Config: idp.ProviderConfig{LDAP: &idp.LDAPConfig{Host: "127.0.0.1", Port: 1, BaseDN: "dc=example,dc=org", Security: "none"}}}
	require.NoError(t, server.idpManager.CreateProvider(ctx, provider))
	t.Cleanup(func() { _ = server.idpManager.DeleteProvider(ctx, provider.ID) })

	edit := func(callerTenant string, body map[string]interface{}) int {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := createAuthenticatedRequest("PUT", "/", strings.NewReader(string(raw)), callerTenant, "admin-"+callerTenant, true)
		req = mux.SetURLVars(req, map[string]string{"id": provider.ID})
		rr := httptest.NewRecorder()
		server.handleUpdateIDP(rr, req)
		return rr.Code
	}
	bodyNaming := func(tenant *string) map[string]interface{} {
		body := map[string]interface{}{"name": "LDAP a, edited", "type": "ldap", "status": "active",
			"config": map[string]interface{}{"ldap": map[string]interface{}{"host": "127.0.0.1", "port": 1, "base_dn": "dc=example,dc=org"}}}
		if tenant != nil {
			body["tenantId"] = *tenant
		}
		return body
	}
	tenantOf := func() string {
		stored, err := server.idpManager.GetProvider(ctx, provider.ID)
		require.NoError(t, err)
		return stored.TenantID
	}
	global, other := "", "tenant-edit-b"

	require.Equal(t, http.StatusOK, edit("tenant-edit-a", bodyNaming(nil)), "as the console sends it")
	assert.Equal(t, "tenant-edit-a", tenantOf())
	require.Equal(t, http.StatusOK, edit("tenant-edit-a", bodyNaming(&global)))
	assert.Equal(t, "tenant-edit-a", tenantOf(), "not made global")
	require.Equal(t, http.StatusOK, edit("tenant-edit-a", bodyNaming(&other)))
	assert.Equal(t, "tenant-edit-a", tenantOf(), "not moved to another tenant")

	require.Equal(t, http.StatusOK, edit("", bodyNaming(&other)))
	assert.Equal(t, "tenant-edit-b", tenantOf(), "a global administrator moves it")
}
