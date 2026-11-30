package ldap

import (
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/maxiofs/maxiofs/internal/idp"
	"github.com/maxiofs/maxiofs/internal/idp/ldap/ldaptest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	readerDN = "cn=reader,dc=acme,dc=test"
	annDN    = "uid=ann,ou=people,dc=acme,dc=test"
	bobDN    = "uid=bob,ou=people,dc=acme,dc=test"
	opsDN    = "cn=ops,ou=groups,dc=acme,dc=test"
	devDN    = "cn=dev,ou=groups,dc=acme,dc=test"
)

// acmeDirectory is a directory with a reader to bind as, Ann in ops by her
// memberOf, and Bob in dev by the group's member.
func acmeDirectory(t *testing.T, mode string) (*ldaptest.Server, *idp.LDAPConfig) {
	t.Helper()
	server := ldaptest.Start(t, ldaptest.Options{Mode: mode, Entries: []ldaptest.Entry{
		{DN: readerDN, Password: "reader-pass", Attrs: map[string][]string{"objectClass": {"organizationalRole"}}},
		{DN: annDN, Password: "ann-pass", Attrs: map[string][]string{
			"objectClass": {"person"}, "uid": {"ann"}, "mail": {"ann@acme.test"}, "displayName": {"Ann Smith"}, "memberOf": {opsDN}}},
		{DN: bobDN, Password: "bob-pass", Attrs: map[string][]string{
			"objectClass": {"person"}, "uid": {"bob"}, "mail": {"bob@acme.test"}, "displayName": {"Bob Jones"}}},
		{DN: opsDN, Attrs: map[string][]string{"objectClass": {"group"}, "cn": {"ops"}, "member": {annDN}}},
		{DN: devDN, Attrs: map[string][]string{"objectClass": {"group"}, "cn": {"dev"}, "member": {bobDN}}},
	}})
	return server, &idp.LDAPConfig{
		Host: server.Host, Port: server.Port, Security: mode,
		BindDN: readerDN, BindPassword: "reader-pass", BaseDN: "dc=acme,dc=test",
		UserFilter: "(objectClass=person)", GroupFilter: "(objectClass=group)",
		AttrUsername: "uid", AttrEmail: "mail", AttrDisplayName: "displayName",
	}
}

// A user of the directory signs in with its password, and comes with its
// groups: those its memberOf names and those whose member it is.
func TestADirectoryUserSignsInWithItsGroups(t *testing.T) {
	_, config := acmeDirectory(t, ldaptest.ModeNone)
	provider := NewProvider(config)
	ctx := context.Background()

	ann, err := provider.AuthenticateUser(ctx, "ann", "ann-pass")
	require.NoError(t, err)
	assert.Equal(t, "ann@acme.test", ann.Email)
	assert.Equal(t, "Ann Smith", ann.DisplayName)
	assert.Equal(t, []string{opsDN}, ann.Groups, "by memberOf")
	bob, err := provider.AuthenticateUser(ctx, "bob", "bob-pass")
	require.NoError(t, err)
	assert.Equal(t, []string{devDN}, bob.Groups, "by the group's member")
	again, err := provider.Revalidate(ctx, *ann.Grant)
	require.NoError(t, err, "a session revalidated with its directory")
	assert.Equal(t, "ann@acme.test", again.Email)

	_, err = provider.AuthenticateUser(ctx, "ann", "wrong")
	assert.Error(t, err)
	assert.False(t, errors.Is(err, idp.ErrUnavailable), "a wrong password is no directory down")
	_, err = provider.AuthenticateUser(ctx, "nobody", "x")
	assert.Error(t, err)
	assert.False(t, errors.Is(err, idp.ErrUnavailable))
}

// The directory's users and groups are found as the console looks for them,
// and a search that passes its limit gives what came within it.
func TestADirectoryIsSearched(t *testing.T) {
	_, config := acmeDirectory(t, ldaptest.ModeNone)
	provider := NewProvider(config)
	ctx := context.Background()
	names := func(users []idp.ExternalUser) []string {
		var got []string
		for _, u := range users {
			got = append(got, u.Username)
		}
		sort.Strings(got)
		return got
	}

	users, err := provider.SearchUsers(ctx, "acme.test", 10)
	require.NoError(t, err)
	assert.Equal(t, []string{"ann", "bob"}, names(users), "by email")
	users, err = provider.SearchUsers(ctx, "Smith", 10)
	require.NoError(t, err)
	assert.Equal(t, []string{"ann"}, names(users), "by display name, without case")
	users, err = provider.SearchUsers(ctx, "acme.test", 1)
	require.NoError(t, err)
	assert.Len(t, users, 1, "the limit")
	groups, err := provider.SearchGroups(ctx, "op", 10)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	members, err := provider.GetGroupMembers(ctx, opsDN)
	require.NoError(t, err)
	assert.Equal(t, []string{"ann"}, names(members))
}

// A directory that does not answer, one that refuses its reader, and one whose
// certificate is not trusted are unavailable: they tell nothing of the user.
func TestADirectoryThatCannotBeReachedIsUnavailable(t *testing.T) {
	ctx := context.Background()
	server, config := acmeDirectory(t, ldaptest.ModeNone)
	badReader := *config
	badReader.BindPassword = "wrong"
	_, err := NewProvider(&badReader).AuthenticateUser(ctx, "ann", "ann-pass")
	assert.ErrorIs(t, err, idp.ErrUnavailable, "a reader refused")
	server.Stop()
	_, err = NewProvider(config).AuthenticateUser(ctx, "ann", "ann-pass")
	assert.ErrorIs(t, err, idp.ErrUnavailable, "a directory down")

	for _, mode := range []string{ldaptest.ModeTLS, ldaptest.ModeSTARTTLS} {
		_, config := acmeDirectory(t, mode)
		_, err := NewProvider(config).AuthenticateUser(ctx, "ann", "ann-pass")
		assert.ErrorIs(t, err, idp.ErrUnavailable, "%s with a certificate nobody vouches for", mode)
	}
}
