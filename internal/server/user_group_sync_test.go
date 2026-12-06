package server

// A user or a group another node sends: taken when it changed after this
// node's copy, with this node's lock kept and the members it knows.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sendUser(t *testing.T, s *Server, user cluster.UserData) {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleReceiveUserSync(w, fromPeer(t, http.MethodPost, "/api/internal/cluster/users/sync", user))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

func sendGroup(t *testing.T, s *Server, group groupSyncPayload) {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleReceiveGroupSync(w, fromPeer(t, http.MethodPost, "/api/internal/cluster/group-sync", group))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

func column(t *testing.T, s *Server, query string, args ...any) string {
	t.Helper()
	var v string
	require.NoError(t, s.db.QueryRow(query, args...).Scan(&v))
	return v
}

// A user is taken when it changed after this node's copy, never before or in
// the same second. A lock set here by failed sign-ins stays until an unlock
// made after them arrives.
func TestAUserFromAnotherNodeIsTakenWhenNewer(t *testing.T) {
	s := newClusterTestNode(t)
	user := cluster.UserData{ID: "synced", Username: "synced", DisplayName: "First", Status: auth.UserStatusActive,
		Roles: `["user"]`, Policies: "[]", Metadata: "{}", CreatedAt: 100, UpdatedAt: 100, TwoFactorSetupAt: 150}
	name := func() string { return column(t, s, `SELECT display_name FROM users WHERE id = 'synced'`) }
	twoFactorSince := func() int64 {
		stored, err := s.authManager.GetUser(context.Background(), "synced")
		require.NoError(t, err)
		return stored.TwoFactorSetupAt
	}

	sendUser(t, s, user)
	assert.Equal(t, "First", name(), "a user this node lacks")
	assert.Equal(t, int64(150), twoFactorSince())

	user.DisplayName, user.UpdatedAt = "Same second", 100
	sendUser(t, s, user)
	user.DisplayName, user.UpdatedAt = "Older", 99
	sendUser(t, s, user)
	assert.Equal(t, "First", name(), "not newer than this node's copy")

	_, err := s.db.Exec(`UPDATE users SET failed_login_attempts = 5, locked_until = 9999999999, last_failed_login = 500 WHERE id = 'synced'`)
	require.NoError(t, err)
	locked := func() string {
		return column(t, s, `SELECT failed_login_attempts || '/' || locked_until FROM users WHERE id = 'synced'`)
	}
	user.DisplayName, user.UpdatedAt, user.UnlockedAt, user.TwoFactorSetupAt = "Newer", 200, 400, 250
	sendUser(t, s, user)
	assert.Equal(t, "Newer", name())
	assert.Equal(t, int64(250), twoFactorSince())
	assert.Equal(t, "5/9999999999", locked(), "an unlock before the failed sign-ins keeps their lock")

	user.UpdatedAt, user.UnlockedAt = 300, 600
	sendUser(t, s, user)
	assert.Equal(t, "0/0", locked(), "an unlock after them clears it")
	assert.Equal(t, "600", column(t, s, `SELECT unlocked_at FROM users WHERE id = 'synced'`))
}

// A user this node has under another ID with the same name is the user the
// other node sends: it takes that ID, its keys with it.
func TestAUserNamedAsOneHereTakesItsID(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	require.NoError(t, s.authManager.CreateUser(ctx, &auth.User{ID: "local-id", Username: "ops", Status: auth.UserStatusActive,
		Roles: []string{auth.RoleUser}, CreatedAt: 1, UpdatedAt: 1}))
	key, err := s.authManager.GenerateAccessKey(ctx, "local-id")
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO groups (id, name, created_at, updated_at) VALUES ('ops-group', 'ops-group', 1, 1)`)
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO group_members (group_id, user_id, added_at) VALUES ('ops-group', 'local-id', 1)`)
	require.NoError(t, err)
	session, err := s.authManager.IssueSTSSession(ctx, "local-id", 900, "")
	require.NoError(t, err)

	sendUser(t, s, cluster.UserData{ID: "canonical-id", Username: "ops", DisplayName: "Ops", Status: auth.UserStatusActive,
		Roles: `["user"]`, Policies: "[]", Metadata: "{}", CreatedAt: 1, UpdatedAt: time.Now().Unix() + 60})

	assert.False(t, hasRow(t, s, `SELECT COUNT(*) FROM users WHERE id = 'local-id'`))
	assert.Equal(t, "Ops", column(t, s, `SELECT display_name FROM users WHERE id = 'canonical-id'`))
	assert.Equal(t, "canonical-id", column(t, s, `SELECT user_id FROM access_keys WHERE access_key_id = ?`, key.AccessKeyID))
	assert.Equal(t, "canonical-id", column(t, s, `SELECT user_id FROM group_members WHERE group_id = 'ops-group'`))
	assert.Equal(t, "canonical-id", column(t, s, `SELECT user_id FROM sts_sessions WHERE temp_access_key_id = ?`, session.TempAccessKeyID))
}

// A group's row is taken when it changed after this node's copy; its members
// are the ones it sends that this node knows, and in the same second only
// they change.
func TestAGroupFromAnotherNodeTakesItsMembers(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	for _, id := range []string{"m1", "m2"} {
		require.NoError(t, s.authManager.CreateUser(ctx, &auth.User{ID: id, Username: id, Status: auth.UserStatusActive,
			Roles: []string{auth.RoleUser}, CreatedAt: 1, UpdatedAt: 1}))
	}
	members := func() []string {
		rows, err := s.db.Query(`SELECT user_id FROM group_members WHERE group_id = 'g' ORDER BY user_id`)
		require.NoError(t, err)
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		return ids
	}
	name := func() string { return column(t, s, `SELECT name FROM groups WHERE id = 'g'`) }

	sendGroup(t, s, groupSyncPayload{ID: "g", Name: "ops", CreatedAt: 1, UpdatedAt: 10, MemberIDs: []string{"m1", "not-here-yet"}})
	assert.Equal(t, "ops", name())
	assert.Equal(t, []string{"m1"}, members(), "a member this node does not know yet is left out")

	sendGroup(t, s, groupSyncPayload{ID: "g", Name: "renamed", CreatedAt: 1, UpdatedAt: 10, MemberIDs: []string{"m2"}})
	assert.Equal(t, "ops", name(), "the same second: the row stays")
	assert.Equal(t, []string{"m2"}, members(), "the same second: the members are taken")

	sendGroup(t, s, groupSyncPayload{ID: "g", Name: "renamed", TenantID: "", CreatedAt: 1, UpdatedAt: 11, MemberIDs: []string{"m1", "m2"}})
	assert.Equal(t, "renamed", name())
	assert.Equal(t, []string{"m1", "m2"}, members())
	global, err := s.authManager.GetGroupByName(ctx, "renamed", "")
	require.NoError(t, err, "a global group is found as global")
	assert.Equal(t, "g", global.ID)

	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "t1", Name: "t1", Status: auth.TenantStatusActive}))
	sendGroup(t, s, groupSyncPayload{ID: "g2", Name: "ops", TenantID: "t1", CreatedAt: 1, UpdatedAt: 10})
	ofTenant, err := s.authManager.GetGroupByName(ctx, "ops", "t1")
	require.NoError(t, err, "a tenant's group stays its tenant's")
	assert.Equal(t, "g2", ofTenant.ID)
}
