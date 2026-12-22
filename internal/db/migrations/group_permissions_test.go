package migrations

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A permission on a bucket that lost its group gets back the one group that
// has the bucket's policy; one that could be of several is left alone.
func TestAPermissionThatLostItsGroupGetsItBack(t *testing.T) {
	db := createTestDB(t)
	require.NoError(t, NewMigrationManager(db, nil).Migrate())
	exec := func(query string, args ...any) {
		_, err := db.Exec(query, args...)
		require.NoError(t, err)
	}
	for _, g := range []string{"g1", "g2", "g3"} {
		exec(`INSERT INTO groups (id, name, display_name, description, created_at, updated_at) VALUES (?, ?, '', '', 1, 1)`, g, g)
	}
	grant := func(id, bucket string, group any) {
		exec(`INSERT INTO bucket_permissions (id, bucket_name, group_id, permission_level, granted_by, granted_at) VALUES (?, ?, ?, 'read', 'admin', 1)`, id, bucket, group)
	}
	policy := func(group, bucket string) {
		exec(`INSERT INTO iam_inline_policies (target_type, target_id, name, document, created_at, updated_at) VALUES ('group', ?, ?, '{}', 1, 1)`, group, "bucket-"+bucket)
	}
	policy("g1", "one")
	policy("g2", "one")
	grant("lost-one", "one", nil)
	grant("kept-one", "one", "g2")
	policy("g1", "two")
	policy("g3", "two")
	grant("lost-two", "two", nil)

	tx, err := db.Begin()
	require.NoError(t, err)
	require.NoError(t, migration26_v1130_GroupBucketPermissions().Up(tx))
	require.NoError(t, tx.Commit())

	group := func(id string) (g *string) {
		require.NoError(t, db.QueryRow(`SELECT group_id FROM bucket_permissions WHERE id = ?`, id).Scan(&g))
		return g
	}
	require.NotNil(t, group("lost-one"))
	assert.Equal(t, "g1", *group("lost-one"))
	assert.Equal(t, "g2", *group("kept-one"))
	assert.Nil(t, group("lost-two"), "of g1 or g3")
}
