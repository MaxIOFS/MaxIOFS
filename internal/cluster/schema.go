package cluster

import (
	"context"
	"database/sql"
	"fmt"
)

const Schema = `
-- Cluster configuration for this node
CREATE TABLE IF NOT EXISTS cluster_config (
    node_id TEXT PRIMARY KEY,
    node_name TEXT NOT NULL,
    cluster_token TEXT NOT NULL,
    is_cluster_enabled INTEGER NOT NULL DEFAULT 0,
    region TEXT DEFAULT '',
    ca_cert TEXT DEFAULT '',
    ca_key TEXT DEFAULT '',
    node_cert TEXT DEFAULT '',
    node_key TEXT DEFAULT '',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Cluster nodes (other nodes in the cluster)
CREATE TABLE IF NOT EXISTS cluster_nodes (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    endpoint TEXT NOT NULL,
    api_url TEXT DEFAULT '',
    node_token TEXT NOT NULL,
    region TEXT DEFAULT '',
    priority INTEGER NOT NULL DEFAULT 100,
    health_status TEXT NOT NULL DEFAULT 'unknown',
    last_health_check TIMESTAMP,
    last_seen TIMESTAMP,
    latency_ms INTEGER NOT NULL DEFAULT 0,
    capacity_total INTEGER NOT NULL DEFAULT 0,
    capacity_used INTEGER NOT NULL DEFAULT 0,
    bucket_count INTEGER NOT NULL DEFAULT 0,
    metadata TEXT DEFAULT '{}',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    is_stale BOOLEAN NOT NULL DEFAULT 0,
    last_local_write_at TIMESTAMP,
    unavailable_since TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_cluster_nodes_region ON cluster_nodes(region);
CREATE INDEX IF NOT EXISTS idx_cluster_nodes_health ON cluster_nodes(health_status);
CREATE INDEX IF NOT EXISTS idx_cluster_nodes_priority ON cluster_nodes(priority);

-- Health check history for monitoring trends
CREATE TABLE IF NOT EXISTS cluster_health_history (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    node_id TEXT NOT NULL,
    health_status TEXT NOT NULL,
    latency_ms INTEGER DEFAULT 0,
    timestamp TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    error_message TEXT DEFAULT '',
    FOREIGN KEY (node_id) REFERENCES cluster_nodes(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_cluster_health_node ON cluster_health_history(node_id);
CREATE INDEX IF NOT EXISTS idx_cluster_health_timestamp ON cluster_health_history(timestamp);
CREATE INDEX IF NOT EXISTS idx_cluster_health_status ON cluster_health_history(health_status);

-- Initial sync jobs: one per node a sync sends the objects to
CREATE TABLE IF NOT EXISTS ha_sync_jobs (
    id                      INTEGER PRIMARY KEY AUTOINCREMENT,
    target_node_id          TEXT NOT NULL,
    status                  TEXT NOT NULL DEFAULT 'running',
    objects_synced          INTEGER NOT NULL DEFAULT 0,
    last_checkpoint_bucket  TEXT NOT NULL DEFAULT '',
    last_checkpoint_key     TEXT NOT NULL DEFAULT '',
    started_at              TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    completed_at            TIMESTAMP,
    error_message           TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_ha_sync_jobs_node   ON ha_sync_jobs(target_node_id);
CREATE INDEX IF NOT EXISTS idx_ha_sync_jobs_status ON ha_sync_jobs(status);

-- Metadata changes a replica missed, delivered in order when it is back
CREATE TABLE IF NOT EXISTS ha_pending_metadata_ops (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    node_id    TEXT NOT NULL,
    bucket     TEXT NOT NULL,
    op         TEXT NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ha_pending_metadata_ops_node ON ha_pending_metadata_ops(node_id, id);

-- Buckets deleted here or reported deleted by another node, dated to the
-- nanosecond like a bucket's configuration so the two can be ordered
CREATE TABLE IF NOT EXISTS ha_bucket_tombstones (
    path       TEXT PRIMARY KEY,
    deleted_at INTEGER NOT NULL
);

-- The version of each row every node holds, dated to the nanosecond, and the
-- deletions of such rows
CREATE TABLE IF NOT EXISTS ha_row_versions (
    tbl     TEXT NOT NULL,
    id      TEXT NOT NULL,
    version INTEGER NOT NULL,
    deleted INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (tbl, id)
);
`

// addedColumns are the columns added to a table after its first release, for
// the databases made before.
var addedColumns = []struct{ table, name, definition string }{
	{"cluster_config", "ca_cert", "TEXT DEFAULT ''"},
	{"cluster_config", "ca_key", "TEXT DEFAULT ''"},
	{"cluster_config", "node_cert", "TEXT DEFAULT ''"},
	{"cluster_config", "node_key", "TEXT DEFAULT ''"},
	// That this node gave its writes their location (see HASyncWorker.PlaceWrites).
	{"cluster_config", "writes_placed", "INTEGER NOT NULL DEFAULT 0"},
	{"cluster_nodes", "is_stale", "BOOLEAN NOT NULL DEFAULT 0"},
	{"cluster_nodes", "last_local_write_at", "TIMESTAMP"},
	{"cluster_nodes", "api_url", "TEXT DEFAULT ''"},
	{"cluster_nodes", "unavailable_since", "TIMESTAMP"},
	// The modification time (unix seconds) of the earliest write the node
	// missed while it was not a healthy replica, cleared when it is caught up.
	{"cluster_nodes", "replica_missed_since", "INTEGER"},
	// What every node keeps alike of a node: when those fields last changed,
	// and whether an administrator drained it.
	{"cluster_nodes", "changed_at", "INTEGER NOT NULL DEFAULT 0"},
	{"cluster_nodes", "drained", "INTEGER NOT NULL DEFAULT 0"},
	// When a catch-up of the node began that has not ended.
	{"cluster_nodes", "replica_catchup_since", "INTEGER"},
	// The storage class whose data the node keeps.
	{"cluster_nodes", "storage_class", "TEXT NOT NULL DEFAULT ''"},
}

// InitSchema initializes the cluster database schema
func InitSchema(db *sql.DB) error {
	if _, err := db.Exec(Schema); err != nil {
		return err
	}
	ctx := context.Background()
	have := map[string]map[string]bool{}
	for _, c := range addedColumns {
		if have[c.table] == nil {
			known, err := tableColumns(ctx, db, c.table)
			if err != nil {
				return err
			}
			have[c.table] = known
		}
		if have[c.table][c.name] {
			continue
		}
		if _, err := db.Exec("ALTER TABLE " + c.table + " ADD COLUMN " + c.name + " " + c.definition); err != nil {
			return fmt.Errorf("failed to add column %s: %w", c.name, err)
		}
	}
	return nil
}
