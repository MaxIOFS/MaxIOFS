package migrations

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A permission on a bucket that lost its group gets back the group whose
// policy of its level was written closest to it; a group that has one keeps it.
func TestAPermissionThatLostItsGroupGetsItBack(t *testing.T) {
	db := createTestDB(t)
	require.NoError(t, NewMigrationManager(db, nil).Migrate())
	exec := func(query string, args ...any) {
		_, err := db.Exec(query, args...)
		require.NoError(t, err)
	}
	for _, g := range []string{"g1", "g2", "g3", "g4"} {
		exec(`INSERT INTO groups (id, name, display_name, description, created_at, updated_at) VALUES (?, ?, '', '', 1, 1)`, g, g)
	}
	grant := func(id, bucket, level string, at int, group any) {
		exec(`INSERT INTO bucket_permissions (id, bucket_name, group_id, permission_level, granted_by, granted_at) VALUES (?, ?, ?, ?, 'admin', ?)`, id, bucket, group, level, at)
	}
	policy := func(group, bucket, actions string, at int) {
		exec(`INSERT INTO iam_inline_policies (target_type, target_id, name, document, created_at, updated_at) VALUES ('group', ?, ?, ?, 1, ?)`,
			group, "bucket-"+bucket, `{"Statement":[{"Action":[`+actions+`]}]}`, at)
	}
	const read, write, admin = `"s3:GetObject"`, `"s3:GetObject","s3:PutObject"`, `"s3:PutObject","s3:DeleteBucket"`
	policy("g1", "b", read, 100)
	policy("g2", "b", read, 201)
	policy("g3", "b", write, 100)
	policy("g4", "b", admin, 100)
	grant("p2", "b", "read", 200, nil)
	grant("p1", "b", "read", 100, nil)
	grant("p3", "b", "write", 100, nil)
	grant("p4", "b", "admin", 100, "g4")
	grant("p5", "b", "admin", 100, nil)
	grant("p6", "other", "read", 100, nil)

	tx, err := db.Begin()
	require.NoError(t, err)
	require.NoError(t, migration26_v1130_GroupBucketPermissions().Up(tx))
	require.NoError(t, tx.Commit())

	for id, want := range map[string]string{"p1": "g1", "p2": "g2", "p3": "g3", "p4": "g4", "p5": "", "p6": ""} {
		var got string
		require.NoError(t, db.QueryRow(`SELECT COALESCE(group_id, '') FROM bucket_permissions WHERE id = ?`, id).Scan(&got))
		assert.Equal(t, want, got, id)
	}
}
