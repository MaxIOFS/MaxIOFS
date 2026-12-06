package oauth

import (
	"testing"

	"github.com/maxiofs/maxiofs/internal/idp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const tenantID = "6f1c0a2e-3b4d-4e5f-8a9b-0c1d2e3f4a5b"

// built is the provider the manager builds from cfg, as at a sign-in.
func built(cfg *idp.OAuth2Config) (idp.Provider, error) {
	return idp.NewProvider(&idp.IdentityProvider{Type: idp.TypeOAuth2, Config: idp.ProviderConfig{OAuth2: cfg}}, "")
}

// A Microsoft provider names its tenant in its issuer, by the tenant's ID: with
// /common/ any tenant signs in, and the email Entra gives is a field its
// administrator types. A custom provider at Microsoft's sign-in is held to the
// same, in every Microsoft cloud.
func TestAMicrosoftProviderNamesItsTenant(t *testing.T) {
	ms := "https://login.microsoftonline.com/"
	microsoft := func(issuer, authURL, tokenURL string) *idp.OAuth2Config {
		return &idp.OAuth2Config{Preset: "microsoft", ClientID: "c", ClientSecret: "s", Issuer: issuer, AuthURL: authURL, TokenURL: tokenURL}
	}
	refused := map[string]*idp.OAuth2Config{
		"no issuer":                       microsoft("", "", ""),
		"common":                          microsoft(ms+"common/v2.0", "", ""),
		"organizations":                   microsoft(ms+"organizations/v2.0", "", ""),
		"consumers":                       microsoft(ms+"consumers/v2.0", "", ""),
		"a domain, not the tenant's ID":   microsoft(ms+"contoso.onmicrosoft.com/v2.0", "", ""),
		"an issuer that is not v2.0":      microsoft(ms+tenantID+"/", "", ""),
		"authorization through common":    microsoft(ms+tenantID+"/v2.0", ms+"common/oauth2/v2.0/authorize", ""),
		"tokens from another tenant":      microsoft(ms+tenantID+"/v2.0", "", ms+"0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d/oauth2/v2.0/token"),
		"custom at Microsoft, no issuer":  {Preset: "custom", AuthURL: ms + "common/oauth2/v2.0/authorize", TokenURL: ms + "common/oauth2/v2.0/token"},
		"custom at Microsoft's US cloud":  {Preset: "custom", AuthURL: "https://login.microsoftonline.us/common/oauth2/v2.0/authorize"},
		"custom at Microsoft's China one": {Preset: "custom", TokenURL: "https://login.chinacloudapi.cn/organizations/oauth2/v2.0/token"},
		"custom at login.microsoft.com":   {Preset: "custom", Issuer: "https://login.microsoft.com/common/v2.0"},
	}
	for name, cfg := range refused {
		_, err := built(cfg)
		assert.ErrorIs(t, err, idp.ErrInvalidConfig, name)
	}

	p, err := built(microsoft(ms+tenantID+"/v2.0", "", ""))
	require.NoError(t, err)
	got := p.(*Provider).config
	assert.Equal(t, ms+tenantID+"/oauth2/v2.0/authorize", got.AuthURL, "the tenant's own sign-in")
	assert.Equal(t, ms+tenantID+"/oauth2/v2.0/token", got.TokenURL)

	_, err = built(microsoft(ms+tenantID+"/v2.0", ms+tenantID+"/oauth2/v2.0/authorize", ms+tenantID+"/oauth2/v2.0/token"))
	assert.NoError(t, err, "URLs that name the same tenant")
	_, err = built(&idp.OAuth2Config{Preset: "custom", AuthURL: "https://sso.example.com/auth", TokenURL: "https://sso.example.com/token"})
	assert.NoError(t, err, "a provider elsewhere is not Microsoft's")
	_, err = built(&idp.OAuth2Config{Preset: "google"})
	assert.NoError(t, err)
}

// The check the tenant relies on: an ID token another issuer signed, as one of
// another tenant is, signs nobody in.
func TestAnIDTokenOfAnotherIssuerSignsNobodyIn(t *testing.T) {
	f := startIssuer(t)
	_, err := f.provider().ExchangeCode(t.Context(), "from-another-issuer")
	assert.ErrorContains(t, err, "the ID token does not verify")
}
