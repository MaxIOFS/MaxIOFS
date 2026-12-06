package idp

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A secret sent back as shown, masked, is the one kept; another replaces it.
// A provider that changes type keeps nothing of the other type.
func TestMaskedSecretsAreKept(t *testing.T) {
	existing := ProviderConfig{
		LDAP:   &LDAPConfig{BindPassword: "bind"},
		OAuth2: &OAuth2Config{ClientSecret: "client", DirectoryKey: "key"},
	}
	updated := ProviderConfig{
		LDAP:   &LDAPConfig{BindPassword: MaskedSecret},
		OAuth2: &OAuth2Config{ClientSecret: "new-client", DirectoryKey: MaskedSecret},
	}
	KeepMaskedSecrets(&updated, &existing)
	assert.Equal(t, "bind", updated.LDAP.BindPassword)
	assert.Equal(t, "new-client", updated.OAuth2.ClientSecret)
	assert.Equal(t, "key", updated.OAuth2.DirectoryKey)

	toOAuth := ProviderConfig{OAuth2: &OAuth2Config{ClientSecret: MaskedSecret}}
	KeepMaskedSecrets(&toOAuth, &ProviderConfig{LDAP: &LDAPConfig{BindPassword: "bind"}})
	assert.Equal(t, MaskedSecret, toOAuth.OAuth2.ClientSecret, "no OAuth secret to keep")

	toLDAP := ProviderConfig{LDAP: &LDAPConfig{BindPassword: MaskedSecret}}
	KeepMaskedSecrets(&toLDAP, &ProviderConfig{OAuth2: &OAuth2Config{ClientSecret: "client"}})
	assert.Equal(t, MaskedSecret, toLDAP.LDAP.BindPassword, "no LDAP password to keep")
}
