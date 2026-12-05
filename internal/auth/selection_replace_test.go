package auth

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func inlineNames(t *testing.T, am *authManager, userID string) []string {
	t.Helper()
	policies, err := am.store.ListIAMInlinePolicies(IAMTargetUser, userID)
	require.NoError(t, err)
	var names []string
	for _, p := range policies {
		names = append(names, p.Name)
	}
	return names
}

// Saving a selection replaces the one before: the policies it was written in
// go, and a policy of the user's own stays.
func TestASavedSelectionReplacesTheOneBefore(t *testing.T) {
	am, user, cleanup := setupSTSTest(t)
	defer cleanup()
	require.NoError(t, am.SetUserPermissions(user.ID, &UserPermissions{
		Global: []string{"s3:PutBucketTagging"},
		Buckets: []BucketGrant{
			{Bucket: "one", Actions: []string{"s3:PutBucketVersioning"}},
			{Bucket: "three", Actions: []string{"s3:PutBucketVersioning"}},
		},
	}))
	require.NoError(t, am.store.PutIAMInlinePolicy(IAMTargetUser, user.ID, "own", allowDocument([]string{"s3:GetBucketTagging"})))
	require.ElementsMatch(t, []string{"permissions", "bucket-one", "bucket-three", "own"}, inlineNames(t, am, user.ID))

	require.NoError(t, am.SetUserPermissions(user.ID, &UserPermissions{
		Buckets: []BucketGrant{{Bucket: "two", Actions: []string{"s3:PutBucketVersioning"}}},
	}))
	assert.ElementsMatch(t, []string{"bucket-two", "own"}, inlineNames(t, am, user.ID))

	assert.ErrorIs(t, am.SetUserPermissions(user.ID, nil), ErrIAMInvalidInput)
	assert.ErrorIs(t, am.SetUserPermissions(user.ID, &UserPermissions{Buckets: []BucketGrant{{Actions: []string{"s3:PutBucketVersioning"}}}}), ErrIAMInvalidInput)
	assert.Error(t, am.SetUserPermissions(user.ID, &UserPermissions{Global: []string{"s3:NoSuchAction"}}))
	assert.Error(t, am.SetUserPermissions(user.ID, &UserPermissions{Buckets: []BucketGrant{{Bucket: "two", Actions: []string{"s3:NoSuchAction"}}}}))
	assert.ElementsMatch(t, []string{"bucket-two", "own"}, inlineNames(t, am, user.ID), "a refused selection changes nothing")
}

// A selection whose policies before cannot be removed is refused.
func TestASelectionThatCannotRemoveTheOneBeforeIsRefused(t *testing.T) {
	am, user, cleanup := setupSTSTest(t)
	defer cleanup()
	require.NoError(t, am.SetUserPermissions(user.ID, &UserPermissions{Global: []string{"s3:PutBucketTagging"}}))
	_, err := am.store.db.Exec(`CREATE TRIGGER keep BEFORE DELETE ON iam_inline_policies BEGIN SELECT RAISE(ABORT, 'kept'); END`)
	require.NoError(t, err)

	assert.Error(t, am.SetUserPermissions(user.ID, &UserPermissions{Global: []string{"s3:GetBucketTagging"}}))
}
