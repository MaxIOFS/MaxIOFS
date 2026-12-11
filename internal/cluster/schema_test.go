package cluster

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// columnsOf lists the columns of the cluster tables of db.
func columnsOf(t *testing.T, db *sql.DB) map[string]map[string]bool {
	t.Helper()
	out := map[string]map[string]bool{}
	for _, table := range []string{"cluster_config", "cluster_nodes", "ha_sync_jobs", "ha_pending_metadata_ops", "ha_bucket_tombstones", "ha_row_versions"} {
		rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
		require.NoError(t, err)
		out[table] = map[string]bool{}
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name))
			out[table][name] = true
		}
		require.NoError(t, rows.Close())
	}
	return out
}

func openSchemaDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "cluster.db"))
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

// A database made by the first cluster release gets every table and column a
// new one has, and a second start changes nothing.
func TestAnOldClusterDatabaseGetsTheNewColumns(t *testing.T) {
	fresh := openSchemaDB(t)
	require.NoError(t, InitSchema(fresh))

	old := openSchemaDB(t)
	_, err := old.ExecContext(context.Background(), `
		CREATE TABLE cluster_config (node_id TEXT PRIMARY KEY, node_name TEXT NOT NULL, cluster_token TEXT NOT NULL,
			is_cluster_enabled INTEGER NOT NULL DEFAULT 0, region TEXT DEFAULT '', created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP);
		CREATE TABLE cluster_nodes (id TEXT PRIMARY KEY, name TEXT NOT NULL, endpoint TEXT NOT NULL, node_token TEXT NOT NULL,
			region TEXT DEFAULT '', priority INTEGER NOT NULL DEFAULT 100, health_status TEXT NOT NULL DEFAULT 'unknown',
			last_health_check TIMESTAMP, last_seen TIMESTAMP, latency_ms INTEGER NOT NULL DEFAULT 0,
			capacity_total INTEGER NOT NULL DEFAULT 0, capacity_used INTEGER NOT NULL DEFAULT 0, bucket_count INTEGER NOT NULL DEFAULT 0,
			metadata TEXT DEFAULT '{}', created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP);`)
	require.NoError(t, err)
	require.NoError(t, InitSchema(old))
	require.NoError(t, InitSchema(old))
	require.Equal(t, columnsOf(t, fresh), columnsOf(t, old))
}
