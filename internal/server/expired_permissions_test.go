package server

import (
	"context"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A permission on a bucket past its date gives nothing: it goes with the
// policy it was written as, a user's, a group's or a tenant's. One still to
// expire, or without a date, stays.
func TestAnExpiredBucketPermissionGivesNothing(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "t1", Name: "t1", Status: auth.TenantStatusActive}))
	require.NoError(t, s.authManager.CreateGroup(ctx, &auth.Group{ID: "g1", Name: "g1", CreatedAt: 1, UpdatedAt: 1}))
	user := consoleUserOf(t, s, "svc", "", auth.RoleUser)
	past, future := time.Now().Add(-time.Second).Unix(), time.Now().Add(time.Hour).Unix()
	grant := func(bucket, userID, tenantID string, expires int64) {
		require.NoError(t, s.authManager.GrantBucketAccess(ctx, bucket, userID, tenantID, "read", "admin", expires))
	}
	grant("past", user.ID, "", past)
	grant("past", "", "t1", past)
	require.NoError(t, s.authManager.GrantGroupBucketAccess(ctx, "past", "g1", "read", "admin", past))
	grant("future", user.ID, "", future)
	grant("always", user.ID, "", 0)

	s.dropExpiredBucketPermissions(ctx)

	for bucket, want := range map[string]int64{"past": 0, "future": 1, "always": 1} {
		assert.Equal(t, want, intOf(t, s, `SELECT COUNT(*) FROM bucket_permissions WHERE bucket_name = ?`, bucket), bucket)
		assert.Equal(t, want, intOf(t, s, `SELECT COUNT(*) FROM iam_inline_policies WHERE name = ?`, "bucket-"+bucket), bucket)
	}
}

// A permission given a later date on another node, while this one was away
// with the date before, is not taken away by it.
func TestAnExpiredCopyDoesNotTakeAwayThePermissionRenewedElsewhere(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	user := consoleUserOf(t, s, "svc", "", auth.RoleUser)
	require.NoError(t, s.authManager.GrantBucketAccess(ctx, "b1", user.ID, "", "read", "admin", time.Now().Add(-time.Second).Unix()))
	renewed := time.Now().Add(-time.Minute).Unix()
	for _, change := range []string{`UPDATE bucket_permissions SET granted_at = ?`, `UPDATE iam_inline_policies SET updated_at = ? WHERE name = 'bucket-b1'`} {
		_, err := s.db.ExecContext(ctx, change, renewed-60)
		require.NoError(t, err)
	}
	var id string
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT id FROM bucket_permissions`).Scan(&id))

	s.dropExpiredBucketPermissions(ctx)

	deleted, err := cluster.HasDeletion(ctx, s.db, cluster.EntityTypeBucketPermission, id)
	require.NoError(t, err)
	assert.False(t, deleted, "the permission")
	policy := cluster.IAMInlinePolicyID(auth.IAMTargetUser, user.ID, "bucket-b1")
	old, err := cluster.DeletionSupersedes(ctx, s.db, cluster.EntityTypeIAMInlinePolicy, policy, renewed-60)
	require.NoError(t, err)
	assert.True(t, old, "the policy that expired is not taken back from another node")
	current, err := cluster.DeletionSupersedes(ctx, s.db, cluster.EntityTypeIAMInlinePolicy, policy, renewed)
	require.NoError(t, err)
	assert.False(t, current, "the renewed policy")
}
