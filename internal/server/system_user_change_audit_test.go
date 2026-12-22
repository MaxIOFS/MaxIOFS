package server

import (
	"context"
	"testing"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/idp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What changes a user with nobody signed in, the provider's groups at sign-in
// or the directory sync, is in the audit log as the system's doing.
func TestSystemChangesToAUserAreAudited(t *testing.T) {
	s := auditedNode(t)
	ctx := context.Background()
	provider := idp.IdentityProvider{Name: "Audit LDAP", Type: idp.TypeLDAP, Status: idp.StatusActive,
		Config: idp.ProviderConfig{LDAP: &idp.LDAPConfig{Host: "ldap.test.com", Port: 389, BaseDN: "dc=test,dc=com", Security: "none"}}}
	require.NoError(t, s.idpManager.CreateProvider(ctx, &provider))
	require.NoError(t, s.idpManager.CreateGroupMapping(ctx, &idp.GroupMapping{ProviderID: provider.ID, ExternalGroup: "cn=staff", Role: auth.RoleUser}))
	user := &auth.User{ID: "sys-marta", Username: "sys-marta", Roles: []string{auth.RoleReadOnly}, AuthProvider: "ldap:" + provider.ID}
	markGroupManaged(user)
	require.NoError(t, s.authManager.CreateUser(ctx, user))

	_, allowed := s.applyProviderGroups(ctx, user, &idp.ExternalUser{Groups: []string{"cn=staff"}})
	require.True(t, allowed)
	require.True(t, s.deactivateForDirectory(ctx, user, "gone from the directory"))
	require.True(t, s.reactivateForDirectory(ctx, user))

	var statuses []any
	for _, e := range auditedEvents(t, s, audit.EventTypeUserUpdated) {
		if e.ResourceID == user.ID {
			assert.Equal(t, "system", e.UserID)
			statuses = append(statuses, e.Details["status"])
		}
	}
	assert.ElementsMatch(t, []any{auth.UserStatusActive, auth.UserStatusInactive, auth.UserStatusActive}, statuses)
}
