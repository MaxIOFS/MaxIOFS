package replication

import (
	"database/sql"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func countRows(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow(query).Scan(&n))
	return n
}

// captureLog collects what the standard logger logs during the test.
func captureLog(t *testing.T) *logtest.Hook {
	t.Helper()
	std := logrus.StandardLogger()
	hook := new(logtest.Hook)
	saved, level := std.ReplaceHooks(make(logrus.LevelHooks)), std.GetLevel()
	std.AddHook(hook)
	std.SetLevel(logrus.InfoLevel)
	t.Cleanup(func() { std.ReplaceHooks(saved); std.SetLevel(level) })
	return hook
}

// An old replication schema, from before a rule named its destination by S3
// endpoint, is replaced at the start, with or without rules: the rules it
// held are dropped, with a warning.
func TestAnOldReplicationSchemaIsReplaced(t *testing.T) {
	hook := captureLog(t)
	for _, rules := range []int{0, 1} {
		hook.Reset()
		db := setupTestDB(t)
		for _, stmt := range []string{
			`CREATE TABLE replication_rules (id TEXT PRIMARY KEY, tenant_id TEXT, source_bucket TEXT, destination_tenant TEXT)`,
			`CREATE TABLE replication_queue (id INTEGER PRIMARY KEY, rule_id TEXT)`,
			`CREATE TABLE replication_status (id INTEGER PRIMARY KEY, rule_id TEXT)`,
		} {
			_, err := db.Exec(stmt)
			require.NoError(t, err)
		}
		for i := range rules {
			_, err := db.Exec(`INSERT INTO replication_rules VALUES (?, 't', 'b', 'other')`, string(rune('a'+i)))
			require.NoError(t, err)
		}

		require.NoError(t, InitSchema(db))

		assert.Equal(t, 1, countRows(t, db, `SELECT COUNT(*) FROM pragma_table_info('replication_rules') WHERE name = 'destination_endpoint'`))
		assert.Equal(t, 1, countRows(t, db, `SELECT COUNT(*) FROM pragma_table_info('replication_queue') WHERE name = 'object_key'`))
		assert.Equal(t, 1, countRows(t, db, `SELECT COUNT(*) FROM pragma_table_info('replication_status') WHERE name = 'source_key'`))
		assert.Zero(t, countRows(t, db, `SELECT COUNT(*) FROM replication_rules`), "rules: %d", rules)
		var warned []any
		for _, entry := range hook.AllEntries() {
			if entry.Level == logrus.WarnLevel {
				warned = append(warned, entry.Data["existing_rules"])
			}
		}
		if rules == 0 {
			assert.Empty(t, warned)
		} else {
			assert.Equal(t, []any{rules}, warned)
		}
		require.NoError(t, db.Close())
	}
}

// A current schema keeps its rules at the start.
func TestACurrentReplicationSchemaKeepsItsRules(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	require.NoError(t, InitSchema(db))
	_, err := db.Exec(`INSERT INTO replication_rules (id, tenant_id, source_bucket, destination_endpoint, destination_bucket, destination_access_key, destination_secret_key)
		VALUES ('r', 't', 'b', 'http://e', 'd', 'k', 's')`)
	require.NoError(t, err)

	require.NoError(t, InitSchema(db))

	assert.Equal(t, 1, countRows(t, db, `SELECT COUNT(*) FROM replication_rules`))
}
