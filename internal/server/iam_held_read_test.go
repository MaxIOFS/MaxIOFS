package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A user is deleted only once what it holds in IAM is read whole: a deletion
// that could not tell the other nodes what to drop is refused, and the user
// stays.
func TestAUserIsDeletedOnlyWhenWhatItHoldsIsRead(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	root := consoleUserOf(t, s, "root", "", auth.RoleAdmin)
	consoleUserOf(t, s, "leaving", "", auth.RoleUser)
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "acme", Name: "acme", Status: "active"}))
	consoleUserOf(t, s, "acme-user", "acme", auth.RoleUser)
	held, err := iamHeldByTarget(ctx, s.db, auth.IAMTargetUser, "leaving")
	require.NoError(t, err)
	assert.Empty(t, held)

	// A row that cannot be read: what the user holds is not known whole.
	for _, id := range []string{"leaving", "acme-user"} {
		_, err = s.db.ExecContext(ctx, `INSERT INTO iam_inline_policies (target_type, target_id, name, document, created_at, updated_at)
			VALUES (?, ?, 'p', '{}', 0, 'not a time')`, auth.IAMTargetUser, id)
		require.NoError(t, err)
	}
	_, err = iamHeldByTarget(ctx, s.db, auth.IAMTargetUser, "leaving")
	assert.Error(t, err)
	_, err = s.iamHeldByTenantUsers(ctx, "acme")
	assert.Error(t, err, "what the users of a tenant being deleted hold")

	req := mux.SetURLVars(consoleRequestWith(root, "", "*"), map[string]string{"user": "leaving"})
	rec := httptest.NewRecorder()
	s.handleDeleteUser(rec, req)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	_, err = s.authManager.GetUser(ctx, "leaving")
	assert.NoError(t, err, "the user stays")
}
