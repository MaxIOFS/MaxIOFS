package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/maxiofs/maxiofs/internal/idp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An edit is held to what a new provider is: a name and a type MaxIOFS has.
// The secrets the console shows masked and sends back as shown are kept.
func TestAnEditedProviderIsHeldToWhatANewOneIs(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	provider := &idp.IdentityProvider{Name: "Directory", Type: idp.TypeLDAP, Status: idp.StatusActive,
		Config: idp.ProviderConfig{LDAP: &idp.LDAPConfig{Host: "127.0.0.1", Port: 389, BindDN: "cn=svc", BindPassword: "the-secret",
			UserSearchBase: "ou=people,dc=example,dc=org"}}}
	require.NoError(t, s.idpManager.CreateProvider(ctx, provider))
	update := func(body string) int {
		return consoleAs(admin, s.handleUpdateIDP, http.MethodPut, map[string]string{"id": provider.ID}, body).Code
	}
	const ldap = `"config":{"ldap":{"host":"127.0.0.1","port":389,"bind_dn":"cn=svc","bind_password":"********","user_search_base":"ou=people,dc=example,dc=org"}}`

	assert.Equal(t, http.StatusBadRequest, update(`{"name":"","type":"ldap",`+ldap+`}`), "no name")
	assert.Equal(t, http.StatusBadRequest, update(`{"name":"Directory","type":"kerberos",`+ldap+`}`), "a type MaxIOFS has not")
	assert.Equal(t, http.StatusOK, update(`{"name":"Renamed","type":"ldap","status":"active",`+ldap+`}`))

	saved, err := s.idpManager.GetProvider(ctx, provider.ID)
	require.NoError(t, err)
	assert.Equal(t, "Renamed", saved.Name)
	assert.Equal(t, "the-secret", saved.Config.LDAP.BindPassword, "sent back masked: kept")
}

// An OAuth provider saved without a redirect URI gets the console's callback,
// when the console's public URL is known; one it names is kept.
func TestAnOAuthProviderGetsTheConsolesCallback(t *testing.T) {
	s := newClusterTestNode(t)
	admin := storedUser(t, s, "admin")
	const oauth = `"client_id":"c","client_secret":"s","auth_url":"https://sso.example.com/auth","token_url":"https://sso.example.com/token","userinfo_url":"https://sso.example.com/userinfo"`
	create := func(redirect string) string {
		body := `{"name":"sso` + redirect + `","type":"oauth2","status":"inactive","config":{"oauth2":{"preset":"custom",` + oauth + `,"redirect_uri":"` + redirect + `"}}}`
		rec := consoleAs(admin, s.handleCreateIDP, http.MethodPost, nil, body)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var created struct{ Data idp.IdentityProvider }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		saved, err := s.idpManager.GetProvider(context.Background(), created.Data.ID)
		require.NoError(t, err)
		return saved.Config.OAuth2.RedirectURI
	}

	assert.Equal(t, "http://localhost:8081/api/v1/auth/oauth/callback", create(""))
	assert.Equal(t, "https://proxy.example.org/cb", create("https://proxy.example.org/cb"))
	s.config.PublicConsoleURL = ""
	assert.Empty(t, create(""), "no console URL to give")
}
