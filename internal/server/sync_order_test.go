package server

import (
	"context"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// addAccount stores in s a tenant and a user of it, as a change not sent yet.
func addAccount(t *testing.T, s *Server, tenant, user string) {
	t.Helper()
	now := time.Now().Unix()
	_, err := s.db.Exec(`INSERT INTO tenants (id, name, display_name, description, status, metadata, created_at, updated_at)
		VALUES (?, ?, '', '', 'active', '{}', ?, ?)`, tenant, tenant, now, now)
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO users (id, username, password_hash, display_name, email, status, tenant_id, roles, policies, metadata, created_at, updated_at)
		VALUES (?, ?, 'x', '', '', 'active', ?, '["user"]', '[]', '{}', ?, ?)`, user, user, tenant, now, now)
	require.NoError(t, err)
}

func addGroup(t *testing.T, s *Server, group, user string) {
	t.Helper()
	now := time.Now().Unix()
	_, err := s.db.Exec(`INSERT INTO groups (id, name, created_at, updated_at) VALUES (?, ?, ?, ?)`, group, group, now, now)
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO group_members (group_id, user_id, added_at) VALUES (?, ?, ?)`, group, user, now)
	require.NoError(t, err)
}

// A row sent before what it refers to had its own sync takes it along: a key
// its user, the user its tenant, a permission its group and the group's members.
func TestWhatARowRefersToIsSentBeforeIt(t *testing.T) {
	p := newHAPair(t)
	ctx := context.Background()
	now := time.Now().Unix()

	addAccount(t, p.a, "t1", "u1")
	_, err := p.a.db.Exec(`INSERT INTO access_keys (access_key_id, secret_access_key, user_id, status, created_at, updated_at)
		VALUES ('AKIAORDER', 's', 'u1', 'active', ?, ?)`, now, now)
	require.NoError(t, err)
	p.a.accessKeySyncMgr.SyncNow(ctx)
	assert.True(t, hasRow(t, p.b, `SELECT COUNT(*) FROM access_keys WHERE access_key_id = 'AKIAORDER'`), "the key")

	addAccount(t, p.a, "t2", "u2")
	addGroup(t, p.a, "g2", "u2")
	_, err = p.a.db.Exec(`INSERT INTO bucket_permissions (id, bucket_name, group_id, permission_level, granted_by, granted_at)
		VALUES ('p2', 'b', 'g2', 'read', 'admin', ?)`, now)
	require.NoError(t, err)
	p.a.bucketPermissionSyncMgr.SyncNow(ctx)
	assert.True(t, hasRow(t, p.b, `SELECT COUNT(*) FROM group_members WHERE group_id = 'g2' AND user_id = 'u2'`), "the member")
	assert.True(t, hasRow(t, p.b, `SELECT COUNT(*) FROM bucket_permissions WHERE id = 'p2'`), "the permission")
}

// A group that arrives before one of its members is not kept without it, which
// would take the member out on the node that added it; it is taken once the
// user arrives. A member deleted here is left out.
func TestAGroupIsNotKeptWithoutAMemberNotArrivedYet(t *testing.T) {
	p := newHAPair(t)
	ctx := context.Background()
	member := `SELECT COUNT(*) FROM group_members WHERE group_id = 'g' AND user_id = 'late'`

	addAccount(t, p.a, "t", "late")
	addGroup(t, p.a, "g", "late")
	p.a.groupSyncMgr.Before = nil // the user's own sync failed
	p.a.groupSyncMgr.SyncNow(ctx)
	p.b.groupSyncMgr.SyncNow(ctx)
	assert.True(t, hasRow(t, p.a, member), "the member is still where it was added")

	p.a.userSyncMgr.SyncNow(ctx)
	p.a.groupSyncMgr.SyncNow(ctx)
	assert.True(t, hasRow(t, p.b, member), "the member arrives after its user")

	addAccount(t, p.a, "t9", "gone")
	addGroup(t, p.a, "g9", "gone")
	require.NoError(t, cluster.RecordDeletion(ctx, p.b.db, cluster.EntityTypeUser, "gone", p.bID, time.Now().Unix()))
	p.a.groupSyncMgr.SyncNow(ctx)
	assert.True(t, hasRow(t, p.b, `SELECT COUNT(*) FROM groups WHERE id = 'g9'`), "a deleted member does not hold the group back")
}
