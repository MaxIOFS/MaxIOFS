package auth

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A password an early release kept as a SHA256 hash signs in and is moved to
// bcrypt; an account of an identity provider takes no password.
func TestConsoleSignInWithALegacyOrAnExternalAccount(t *testing.T) {
	manager, tmpDir := setupTestAuthManager(t)
	defer cleanupTestAuthManager(t, tmpDir)
	am := manager.(*authManager)
	now := time.Now().Unix()
	for _, u := range []struct{ id, name, provider string }{
		{"u1", "legacy", ""}, {"u2", "sso", "oauth:google"}, {"u3", "dir", "ldap:corp"},
	} {
		require.NoError(t, am.store.CreateUser(&User{ID: u.id, Username: u.name, Password: hashPasswordSHA256("old-secret"),
			Status: UserStatusActive, Roles: []string{"user"}, AuthProvider: u.provider, CreatedAt: now, UpdatedAt: now}))
		require.NoError(t, am.store.UpdateUserPassword(u.id, hashPasswordSHA256("old-secret")))
	}
	ctx := context.Background()

	_, err := am.ValidateConsoleCredentials(ctx, "legacy", "wrong")
	assert.ErrorIs(t, err, ErrInvalidCredentials)
	for range 2 {
		_, err = am.ValidateConsoleCredentials(ctx, "legacy", "old-secret")
		require.NoError(t, err)
		stored, err := am.store.GetUserByUsername("legacy")
		require.NoError(t, err)
		assert.NotEqual(t, hashPasswordSHA256("old-secret"), stored.Password, "moved to bcrypt")
		assert.True(t, VerifyPassword("old-secret", stored.Password))
	}

	_, err = am.ValidateConsoleCredentials(ctx, "sso", "old-secret")
	assert.ErrorContains(t, err, "SSO")
	_, err = am.ValidateConsoleCredentials(ctx, "dir", "old-secret")
	assert.ErrorIs(t, err, ErrInvalidCredentials)
}
