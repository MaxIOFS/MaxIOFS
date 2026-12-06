package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A password is long enough in characters, not bytes, and holds each class of
// character the settings require.
func TestThePasswordPolicyCountsCharactersAndClasses(t *testing.T) {
	s := newClusterTestNode(t)
	set := func(key, value string) {
		t.Helper()
		require.NoError(t, s.settingsManager.Set(key, value))
	}

	set("security.password_min_length", "8")
	for _, key := range []string{"security.password_require_uppercase", "security.password_require_numbers", "security.password_require_special"} {
		set(key, "false")
	}
	assert.Empty(t, s.validatePasswordPolicy("abcdefgh"))
	assert.Equal(t, "Password must be at least 8 characters", s.validatePasswordPolicy("abcdefg"))
	assert.Equal(t, "Password must be at least 8 characters", s.validatePasswordPolicy("ñññññ"), "five characters, ten bytes")
	assert.Empty(t, s.validatePasswordPolicy(strings.Repeat("a", 72)))
	assert.Equal(t, "Password must be at most 72 bytes", s.validatePasswordPolicy(strings.Repeat("a", 73)), "more than bcrypt keeps")

	set("security.password_require_uppercase", "true")
	assert.Equal(t, "Password must contain at least one uppercase letter", s.validatePasswordPolicy("abcdefgh"))
	set("security.password_require_numbers", "true")
	assert.Equal(t, "Password must contain at least one number", s.validatePasswordPolicy("Abcdefgh"))
	set("security.password_require_special", "true")
	assert.Equal(t, "Password must contain at least one special character", s.validatePasswordPolicy("Abcdefg1"))
	assert.Empty(t, s.validatePasswordPolicy("Abcdef1!"))
	assert.Empty(t, s.validatePasswordPolicy("Ñbcdef1€"), "a symbol and an uppercase letter outside ASCII")
}

// A password is set by its owner, proving the current one, or by who
// administers the owner, who decides whether the owner must replace it. A
// refusal leaves the password as it was. The audit names who set it.
func TestAPasswordIsSetByItsOwnerOrItsAdministrator(t *testing.T) {
	s := auditedNode(t)
	ctx := context.Background()
	const first = "First-pass-12345!"
	for _, u := range []*auth.User{
		{ID: "ana", Username: "ana", Password: first, Status: auth.UserStatusActive, Roles: []string{auth.RoleUser}},
		{ID: "boss", Username: "boss", Password: first, Status: auth.UserStatusActive, Roles: []string{auth.RoleAdmin}},
	} {
		u.CreatedAt, u.UpdatedAt = time.Now().Unix(), time.Now().Unix()
		require.NoError(t, s.authManager.CreateUser(ctx, u))
	}
	ana, boss := storedUser(t, s, "ana"), storedUser(t, s, "boss")
	set := func(caller *auth.User, body string) int {
		return consoleAs(caller, s.handleChangePassword, http.MethodPut, map[string]string{"user": "ana"}, body).Code
	}
	opens := func(password string) bool { return auth.VerifyPassword(password, storedUser(t, s, "ana").Password) }

	assert.Equal(t, http.StatusUnauthorized, set(ana, `{"currentPassword":"wrong","newPassword":"Second-pass-12345!"}`))
	assert.Equal(t, http.StatusBadRequest, set(ana, `{"newPassword":"Second-pass-12345!"}`))
	assert.True(t, opens(first), "refused: the password is as it was")

	assert.Equal(t, http.StatusOK, set(boss, `{"newPassword":"Third-pass-12345!"}`))
	assert.True(t, opens("Third-pass-12345!"))
	assert.False(t, storedUser(t, s, "ana").MustChangePassword, "the administrator did not ask for a change")
	assert.Equal(t, http.StatusOK, set(boss, `{"newPassword":"Fourth-pass-12345!","mustChangePassword":true}`))
	assert.True(t, storedUser(t, s, "ana").MustChangePassword)

	assert.Equal(t, http.StatusOK, set(ana, `{"newPassword":"Fifth-pass-12345!","mustChangePassword":true}`), "a pending change needs no current password")
	assert.True(t, opens("Fifth-pass-12345!"))
	assert.False(t, storedUser(t, s, "ana").MustChangePassword, "the owner's own password is no pending change")

	byWhom := map[string]any{}
	for _, e := range auditedEvents(t, s, audit.EventTypePasswordChanged) {
		byWhom[e.Username] = e.Details["changed_by"]
	}
	assert.Equal(t, map[string]any{"boss": "boss", "ana": nil}, byWhom)
}
