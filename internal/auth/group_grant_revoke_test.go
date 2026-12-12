package auth

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Revoking a group's grant on a bucket drops its row and the policy it was
// stored as; revoking it again changes nothing.
func TestRevokingAGroupsBucketGrantDropsItsPolicy(t *testing.T) {
	store, tmpDir := setupTestStore(t)
	defer cleanupTestAuthManager(t, tmpDir)
	now := time.Now().Unix()
	require.NoError(t, store.CreateGroup(&Group{ID: "g1", Name: "readers", CreatedAt: now, UpdatedAt: now}))
	require.NoError(t, store.GrantGroupBucketAccessScoped("photos", "", "g1", PermissionLevelRead, "admin", 0))
	_, err := store.GetIAMInlinePolicy(IAMTargetGroup, "g1", bucketPolicyName("photos"))
	require.NoError(t, err)

	for range 2 {
		require.NoError(t, store.RevokeGroupBucketAccessScoped("photos", "", "g1"))
		perms, err := store.ListBucketPermissionsScoped("photos", "")
		require.NoError(t, err)
		assert.Empty(t, perms)
		_, err = store.GetIAMInlinePolicy(IAMTargetGroup, "g1", bucketPolicyName("photos"))
		assert.Error(t, err)
	}
}
