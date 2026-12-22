package cluster

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/sirupsen/logrus"
	"strconv"
	"time"
)

// InitReplicationSchema creates all tables needed for cluster synchronization.
// The name is kept for backwards compatibility with existing test setups.
func InitReplicationSchema(db *sql.DB) error {
	ctx := context.Background()
	for _, t := range []struct {
		name   string
		create func(context.Context, *sql.DB) error
	}{
		{"cluster_tenant_sync", createClusterTenantSyncTable},
		{"cluster_user_sync", createClusterUserSyncTable},
		{"cluster_access_key_sync", createClusterAccessKeySyncTable},
		{"cluster_bucket_permission_sync", createClusterBucketPermissionSyncTable},
		{"cluster_idp_provider_sync", createClusterIDPProviderSyncTable},
		{"cluster_group_mapping_sync", createClusterGroupMappingSyncTable},
		{"cluster_group_sync", createClusterGroupSyncTable},
		{"cluster_global_config", createClusterGlobalConfigTable},
		{"cluster_deletion_log", createClusterDeletionLogTable},
		{"IAM", createRemadeIAMTriggers},
		{"ha_scrub_runs", createHAScrubRunsTable},
	} {
		if err := t.create(ctx, db); err != nil {
			return fmt.Errorf("failed to create %s table: %w", t.name, err)
		}
	}
	return nil
}

func createHAScrubRunsTable(ctx context.Context, db *sql.DB) error {
	query := `
	CREATE TABLE IF NOT EXISTS ha_scrub_runs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		cycle_id TEXT NOT NULL,
		started_at TIMESTAMP NOT NULL,
		completed_at TIMESTAMP,
		status TEXT NOT NULL,
		buckets_scanned INTEGER NOT NULL DEFAULT 0,
		objects_compared INTEGER NOT NULL DEFAULT 0,
		divergences_found INTEGER NOT NULL DEFAULT 0,
		divergences_fixed INTEGER NOT NULL DEFAULT 0,
		error_message TEXT
	);
	CREATE INDEX IF NOT EXISTS idx_ha_scrub_runs_started ON ha_scrub_runs(started_at DESC);
	`
	_, err := db.ExecContext(ctx, query)
	return err
}

func createClusterTenantSyncTable(ctx context.Context, db *sql.DB) error {
	query := `
	CREATE TABLE IF NOT EXISTS cluster_tenant_sync (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		source_node_id TEXT NOT NULL,
		destination_node_id TEXT NOT NULL,
		tenant_checksum TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending',
		last_sync_at TIMESTAMP,
		last_error TEXT,
		created_at TIMESTAMP NOT NULL,
		updated_at TIMESTAMP NOT NULL,
		UNIQUE(tenant_id, destination_node_id)
	);
	CREATE INDEX IF NOT EXISTS idx_cluster_tenant_sync_tenant ON cluster_tenant_sync(tenant_id);
	CREATE INDEX IF NOT EXISTS idx_cluster_tenant_sync_dest ON cluster_tenant_sync(destination_node_id);
	CREATE INDEX IF NOT EXISTS idx_cluster_tenant_sync_status ON cluster_tenant_sync(status);
	`
	_, err := db.ExecContext(ctx, query)
	return err
}

func createClusterUserSyncTable(ctx context.Context, db *sql.DB) error {
	query := `
	CREATE TABLE IF NOT EXISTS cluster_user_sync (
		id TEXT PRIMARY KEY,
		user_id TEXT NOT NULL,
		source_node_id TEXT NOT NULL,
		destination_node_id TEXT NOT NULL,
		user_checksum TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending',
		last_sync_at TIMESTAMP,
		last_error TEXT,
		created_at TIMESTAMP NOT NULL,
		updated_at TIMESTAMP NOT NULL,
		UNIQUE(user_id, destination_node_id)
	);
	CREATE INDEX IF NOT EXISTS idx_cluster_user_sync_user ON cluster_user_sync(user_id);
	CREATE INDEX IF NOT EXISTS idx_cluster_user_sync_dest ON cluster_user_sync(destination_node_id);
	CREATE INDEX IF NOT EXISTS idx_cluster_user_sync_status ON cluster_user_sync(status);
	`
	_, err := db.ExecContext(ctx, query)
	return err
}

func createClusterAccessKeySyncTable(ctx context.Context, db *sql.DB) error {
	query := `
	CREATE TABLE IF NOT EXISTS cluster_access_key_sync (
		id TEXT PRIMARY KEY,
		access_key_id TEXT NOT NULL,
		source_node_id TEXT NOT NULL,
		destination_node_id TEXT NOT NULL,
		key_checksum TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending',
		last_sync_at TIMESTAMP,
		last_error TEXT,
		created_at TIMESTAMP NOT NULL,
		updated_at TIMESTAMP NOT NULL,
		UNIQUE(access_key_id, destination_node_id)
	);
	CREATE INDEX IF NOT EXISTS idx_cluster_access_key_sync_key ON cluster_access_key_sync(access_key_id);
	CREATE INDEX IF NOT EXISTS idx_cluster_access_key_sync_dest ON cluster_access_key_sync(destination_node_id);
	CREATE INDEX IF NOT EXISTS idx_cluster_access_key_sync_status ON cluster_access_key_sync(status);
	`
	_, err := db.ExecContext(ctx, query)
	return err
}

func createClusterBucketPermissionSyncTable(ctx context.Context, db *sql.DB) error {
	query := `
	CREATE TABLE IF NOT EXISTS cluster_bucket_permission_sync (
		id TEXT PRIMARY KEY,
		permission_id TEXT NOT NULL,
		source_node_id TEXT NOT NULL,
		destination_node_id TEXT NOT NULL,
		permission_checksum TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending',
		last_sync_at TIMESTAMP,
		last_error TEXT,
		created_at TIMESTAMP NOT NULL,
		updated_at TIMESTAMP NOT NULL,
		UNIQUE(permission_id, destination_node_id)
	);
	CREATE INDEX IF NOT EXISTS idx_cluster_bucket_perm_sync_perm ON cluster_bucket_permission_sync(permission_id);
	CREATE INDEX IF NOT EXISTS idx_cluster_bucket_perm_sync_dest ON cluster_bucket_permission_sync(destination_node_id);
	CREATE INDEX IF NOT EXISTS idx_cluster_bucket_perm_sync_status ON cluster_bucket_permission_sync(status);
	`
	_, err := db.ExecContext(ctx, query)
	return err
}

// globalConfigDefaults are the cluster settings, and their values on a node
// that holds none of its own.
var globalConfigDefaults = map[string]struct {
	value       string
	description string
}{
	"auto_tenant_sync_enabled": {
		value:       "true",
		description: "Enable automatic tenant synchronization between all nodes",
	},
	"tenant_sync_interval_seconds": {
		value:       "30",
		description: "Interval for tenant synchronization checks in seconds",
	},
	"auto_user_sync_enabled": {
		value:       "true",
		description: "Enable automatic user synchronization between all nodes",
	},
	"user_sync_interval_seconds": {
		value:       "30",
		description: "Interval for user synchronization checks in seconds",
	},
	"auto_access_key_sync_enabled": {
		value:       "true",
		description: "Enable automatic access key synchronization between all nodes",
	},
	"access_key_sync_interval_seconds": {
		value:       "30",
		description: "Interval for access key synchronization checks in seconds",
	},
	"auto_bucket_permission_sync_enabled": {
		value:       "true",
		description: "Enable automatic bucket permission synchronization between all nodes",
	},
	"bucket_permission_sync_interval_seconds": {
		value:       "30",
		description: "Interval for bucket permission synchronization checks in seconds",
	},
	"auto_idp_provider_sync_enabled": {
		value:       "true",
		description: "Enable automatic IDP provider synchronization between all nodes",
	},
	"idp_provider_sync_interval_seconds": {
		value:       "30",
		description: "Interval for IDP provider synchronization checks in seconds",
	},
	"auto_group_mapping_sync_enabled": {
		value:       "true",
		description: "Enable automatic IDP group mapping synchronization between all nodes",
	},
	"group_mapping_sync_interval_seconds": {
		value:       "30",
		description: "Interval for IDP group mapping synchronization checks in seconds",
	},
	"auto_group_sync_enabled": {
		value:       "true",
		description: "Enable automatic group and group-membership synchronization between all nodes",
	},
	"group_sync_interval_seconds": {
		value:       "30",
		description: "Interval for group synchronization checks in seconds",
	},
	"ha.replication_factor": {
		value:       "1",
		description: "Cluster-wide replication factor: 1 = no replication, 2 = mirror (tolerates 1 node failure), 3 = triple copy (tolerates 2 node failures)",
	},
	"ha.parity": {
		value:       "false",
		description: "Cut the data of each write in Reed-Solomon data and parity shards over the nodes instead of keeping whole copies: one parity shard up to 4 nodes (tolerates 1 node failure), two from 5 nodes (tolerates 2)",
	},
	"ha.storage_classes": {
		value:       "[]",
		description: "Storage classes kept on nodes of their own, each with its protection, as JSON; every node in no other class is STANDARD",
	},
	"ha.scrub_enabled": {
		value:       "true",
		description: "Enable the anti-entropy scrubber that detects and repairs replica divergences",
	},
	"ha.scrub_interval_hours": {
		value:       "24",
		description: "How often the anti-entropy scrubber runs a full cycle, in hours",
	},
	"ha.scrub_rate_limit": {
		value:       "50",
		description: "Maximum objects per second compared by the anti-entropy scrubber (per node)",
	},
	"ha.scrub_batch_size": {
		value:       "500",
		description: "Number of object keys compared per checksum-batch request",
	},
	"ha.dead_node_threshold_hours": {
		value:       "24",
		description: "Hours a node must remain continuously 'unavailable' before being marked 'dead' and its replicas redistributed",
	},
	"ha.redistribution_check_interval_minutes": {
		value:       "5",
		description: "How often the dead-node reconciler scans for unavailable nodes that crossed the dead threshold",
	},
	"ha.redistribution_enabled": {
		value:       "true",
		description: "Enable automatic redistribution of replicas from dead nodes to healthy nodes (kill-switch)",
	},
	"ha.rebalance_enabled": {
		value:       "true",
		description: "Spread the copies and shards of a class again when a node's fill is more than 10 points from the class's",
	},
	"ha.cluster_degraded_reason": {
		value:       "",
		description: "Non-empty string indicates the cluster cannot maintain the configured replication factor (e.g. insufficient capacity). Cleared automatically when capacity is restored",
	},
	"ha.storage_pressure_threshold_percent": {
		value:       "90",
		description: "Disk-usage percentage at which a healthy node is flipped to 'storage_pressure' and excluded from new-write target selection",
	},
	"ha.storage_pressure_release_percent": {
		value:       "85",
		description: "Disk-usage percentage at which a node in 'storage_pressure' is restored to 'healthy' (must be lower than threshold to provide hysteresis)",
	},
}

func createClusterGlobalConfigTable(ctx context.Context, db *sql.DB) error {
	query := `
	CREATE TABLE IF NOT EXISTS cluster_global_config (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL,
		description TEXT,
		created_at TIMESTAMP NOT NULL,
		updated_at TIMESTAMP NOT NULL
	);
	`
	if _, err := db.ExecContext(ctx, query); err != nil {
		return err
	}

	// A default no one changed is dated at the epoch, so any change made on
	// any node is newer: a node installed after a setting changed takes the
	// change, and its default replaces nothing. A default seeded with the
	// time of its seeding, and never changed, is dated so too.
	epoch := time.Unix(0, 0).UTC()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction for cluster global config defaults: %w", err)
	}
	defer tx.Rollback()
	for key, config := range globalConfigDefaults {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO cluster_global_config (key, value, description, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(key) DO NOTHING
		`, key, config.value, config.description, epoch, epoch)
		if err != nil {
			return fmt.Errorf("failed to insert default config %s: %w", key, err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE cluster_global_config SET created_at = ?, updated_at = ?
			WHERE key = ? AND value = ? AND created_at = updated_at
		`, epoch, epoch, key, config.value); err != nil {
			return fmt.Errorf("failed to date default config %s: %w", key, err)
		}
	}

	return tx.Commit()
}

func createClusterIDPProviderSyncTable(ctx context.Context, db *sql.DB) error {
	query := `
	CREATE TABLE IF NOT EXISTS cluster_idp_provider_sync (
		id TEXT PRIMARY KEY,
		provider_id TEXT NOT NULL,
		source_node_id TEXT NOT NULL,
		destination_node_id TEXT NOT NULL,
		provider_checksum TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending',
		last_sync_at TIMESTAMP,
		last_error TEXT,
		created_at TIMESTAMP NOT NULL,
		updated_at TIMESTAMP NOT NULL,
		UNIQUE(provider_id, destination_node_id)
	);
	CREATE INDEX IF NOT EXISTS idx_cluster_idp_provider_sync_provider ON cluster_idp_provider_sync(provider_id);
	CREATE INDEX IF NOT EXISTS idx_cluster_idp_provider_sync_dest ON cluster_idp_provider_sync(destination_node_id);
	CREATE INDEX IF NOT EXISTS idx_cluster_idp_provider_sync_status ON cluster_idp_provider_sync(status);
	`
	_, err := db.ExecContext(ctx, query)
	return err
}

func createClusterGroupMappingSyncTable(ctx context.Context, db *sql.DB) error {
	query := `
	CREATE TABLE IF NOT EXISTS cluster_group_mapping_sync (
		id TEXT PRIMARY KEY,
		mapping_id TEXT NOT NULL,
		source_node_id TEXT NOT NULL,
		destination_node_id TEXT NOT NULL,
		mapping_checksum TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending',
		last_sync_at TIMESTAMP,
		last_error TEXT,
		created_at TIMESTAMP NOT NULL,
		updated_at TIMESTAMP NOT NULL,
		UNIQUE(mapping_id, destination_node_id)
	);
	CREATE INDEX IF NOT EXISTS idx_cluster_group_mapping_sync_mapping ON cluster_group_mapping_sync(mapping_id);
	CREATE INDEX IF NOT EXISTS idx_cluster_group_mapping_sync_dest ON cluster_group_mapping_sync(destination_node_id);
	CREATE INDEX IF NOT EXISTS idx_cluster_group_mapping_sync_status ON cluster_group_mapping_sync(status);
	`
	_, err := db.ExecContext(ctx, query)
	return err
}

func createClusterGroupSyncTable(ctx context.Context, db *sql.DB) error {
	query := `
	CREATE TABLE IF NOT EXISTS cluster_group_sync (
		id TEXT PRIMARY KEY,
		group_id TEXT NOT NULL,
		source_node_id TEXT NOT NULL,
		destination_node_id TEXT NOT NULL,
		group_checksum TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending',
		last_sync_at TIMESTAMP,
		last_error TEXT,
		created_at TIMESTAMP NOT NULL,
		updated_at TIMESTAMP NOT NULL,
		UNIQUE(group_id, destination_node_id)
	);
	CREATE INDEX IF NOT EXISTS idx_cluster_group_sync_group ON cluster_group_sync(group_id);
	CREATE INDEX IF NOT EXISTS idx_cluster_group_sync_dest ON cluster_group_sync(destination_node_id);
	CREATE INDEX IF NOT EXISTS idx_cluster_group_sync_status ON cluster_group_sync(status);
	`
	_, err := db.ExecContext(ctx, query)
	return err
}

func createClusterDeletionLogTable(ctx context.Context, db *sql.DB) error {
	query := `
	CREATE TABLE IF NOT EXISTS cluster_deletion_log (
		id TEXT PRIMARY KEY,
		entity_type TEXT NOT NULL,
		entity_id TEXT NOT NULL,
		deleted_by_node_id TEXT NOT NULL,
		deleted_at INTEGER NOT NULL,
		seq INTEGER NOT NULL DEFAULT 0,
		UNIQUE(entity_type, entity_id)
	);
	CREATE INDEX IF NOT EXISTS idx_deletion_log_type ON cluster_deletion_log(entity_type);
	CREATE INDEX IF NOT EXISTS idx_deletion_log_deleted_at ON cluster_deletion_log(deleted_at);
	CREATE TABLE IF NOT EXISTS cluster_deletion_log_delivery (
		node_id TEXT PRIMARY KEY,
		delivered_seq INTEGER NOT NULL
	);
	`
	if _, err := db.ExecContext(ctx, query); err != nil {
		return err
	}
	if err := applyDeletionLogSeqMigration(ctx, db); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_deletion_log_seq ON cluster_deletion_log(seq)`); err != nil {
		return err
	}
	return applyDeletionSeqCounterMigration(ctx, db)
}

// createRemadeIAMTriggers dates an IAM entity made again under the name of one
// deleted no earlier than that deletion, or the other nodes would take it for
// what was deleted. A database without the IAM tables needs none.
func createRemadeIAMTriggers(ctx context.Context, db *sql.DB) error {
	for _, t := range []struct{ table, entityType, id, changed string }{
		{"iam_policies", EntityTypeIAMPolicy, "NEW.name", "updated_at"},
		{"iam_roles", EntityTypeIAMRole, "NEW.name", "updated_at"},
		{"iam_inline_policies", EntityTypeIAMInlinePolicy, "NEW.target_type || '/' || NEW.target_id || '/' || NEW.name", "updated_at"},
		{"iam_policy_attachments", EntityTypeIAMAttachment, "NEW.policy_name || '/' || NEW.target_type || '/' || NEW.target_id", "attached_at"},
	} {
		var held int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, t.table).Scan(&held); err != nil {
			return err
		}
		if held == 0 {
			continue
		}
		deletedAt := fmt.Sprintf(`(SELECT deleted_at FROM cluster_deletion_log WHERE entity_type = '%s' AND entity_id = %s)`, t.entityType, t.id)
		if _, err := db.ExecContext(ctx, fmt.Sprintf(`
			CREATE TRIGGER IF NOT EXISTS remade_%[1]s AFTER INSERT ON %[1]s WHEN %[3]s > NEW.%[2]s
			BEGIN UPDATE %[1]s SET %[2]s = %[3]s WHERE rowid = NEW.rowid; END`, t.table, t.changed, deletedAt)); err != nil {
			return err
		}
	}
	return nil
}

// applyDeletionSeqCounterMigration gives the deletion log a sequence that never
// goes back. The sequence was the highest number in the log plus one, so a
// number freed by forgetting the newest deletions was used again, and a node
// sent up to it skipped the deletion given it. The nodes are sent the whole
// log again, once.
func applyDeletionSeqCounterMigration(ctx context.Context, db *sql.DB) error {
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'cluster_deletion_log_counter'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	for _, stmt := range []string{
		`CREATE TABLE cluster_deletion_log_counter (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			last_seq INTEGER NOT NULL
		)`,
		`INSERT INTO cluster_deletion_log_counter (id, last_seq) SELECT 1, MAX(
			(SELECT COALESCE(MAX(seq), 0) FROM cluster_deletion_log),
			(SELECT COALESCE(MAX(delivered_seq), 0) FROM cluster_deletion_log_delivery))`,
		`UPDATE cluster_deletion_log_delivery SET delivered_seq = 0`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// applyDeletionLogSeqMigration adds to a deletion log of an earlier release
// the sequence it is sent to the other nodes in. That log holds no deletion
// times: every received deletion was dated when it arrived, again every 30
// seconds. So its object deletions are dropped, keeping a copy rather than
// removing it on a wrong time, and so are the deletions of IAM entities this
// node holds again.
func applyDeletionLogSeqMigration(ctx context.Context, db *sql.DB) error {
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('cluster_deletion_log') WHERE name = 'seq'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	for _, stmt := range []string{
		`ALTER TABLE cluster_deletion_log ADD COLUMN seq INTEGER NOT NULL DEFAULT 0`,
		`UPDATE cluster_deletion_log SET seq = rowid`,
		`DELETE FROM cluster_deletion_log WHERE entity_type IN ('` + EntityTypeObject + `', '` + EntityTypeObjectVersion + `')`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("deletion log: %w", err)
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT entity_type, entity_id FROM cluster_deletion_log WHERE entity_type IN (?, ?, ?, ?)`,
		EntityTypeIAMPolicy, EntityTypeIAMRole, EntityTypeIAMInlinePolicy, EntityTypeIAMAttachment)
	if err != nil {
		return fmt.Errorf("deletion log: %w", err)
	}
	var held [][2]string
	for rows.Next() {
		var entityType, entityID string
		if err := rows.Scan(&entityType, &entityID); err != nil {
			rows.Close()
			return err
		}
		held = append(held, [2]string{entityType, entityID})
	}
	rows.Close()
	for _, e := range held {
		if _, ok := EntityUpdatedAt(ctx, tx, e[0], e[1]); !ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM cluster_deletion_log WHERE entity_type = ? AND entity_id = ?`, e[0], e[1]); err != nil {
			return fmt.Errorf("deletion log: %w", err)
		}
	}
	return tx.Commit()
}

// GetGlobalConfig retrieves a global configuration value from the cluster config table.
func GetGlobalConfig(ctx context.Context, db *sql.DB, key string) (string, error) {
	var value string
	err := db.QueryRowContext(ctx, `SELECT value FROM cluster_global_config WHERE key = ?`, key).Scan(&value)
	if err != nil {
		return "", err
	}
	return value, nil
}

// syncSetting is a sync's setting: the cluster's value, or its default when
// this node holds none, as a node that just joined until the cluster's
// settings reach it.
func syncSetting(ctx context.Context, db *sql.DB, key string) (string, error) {
	value, err := GetGlobalConfig(ctx, db, key)
	if errors.Is(err, sql.ErrNoRows) {
		return globalConfigDefaults[key].value, nil
	}
	return value, err
}

// SyncEnabled reports whether an automatic sync is on. A setting that cannot
// be read leaves this round out.
func SyncEnabled(ctx context.Context, db *sql.DB, key string) bool {
	value, err := syncSetting(ctx, db, key)
	return err == nil && value == "true"
}

// syncIfEnabled runs a round of a sync when the cluster has it on.
func syncIfEnabled(ctx context.Context, db *sql.DB, key string, sync func(context.Context)) {
	if SyncEnabled(ctx, db, key) {
		sync(ctx)
	}
}

// SyncInterval is a sync's interval: its setting, else its default, else 30
// seconds.
func SyncInterval(ctx context.Context, db *sql.DB, key string, log *logrus.Entry) time.Duration {
	value, err := syncSetting(ctx, db, key)
	if err != nil {
		log.WithError(err).Warn("Failed to read the sync interval, using 30s")
		return 30 * time.Second
	}
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds <= 0 {
		log.WithField("value", value).Warn("Invalid sync interval, using 30s")
		return 30 * time.Second
	}
	return time.Duration(seconds) * time.Second
}

// SetGlobalConfig sets a global configuration value in the cluster config
// table. The change is stamped later than the value it replaces, in the whole
// seconds the other nodes compare: two changes within one second both reach
// them.
func SetGlobalConfig(ctx context.Context, db *sql.DB, key, value string) error {
	now := time.Now()
	at := now.Unix()
	var raw interface{}
	if err := db.QueryRowContext(ctx, `SELECT updated_at FROM cluster_global_config WHERE key = ?`, key).Scan(&raw); err == nil {
		if previous, ok := SQLiteTimestampUnix(raw); ok && previous >= at {
			at = previous + 1
		}
	}
	stamp := time.Unix(at, 0)
	_, err := db.ExecContext(ctx, `
		INSERT INTO cluster_global_config (key, value, created_at, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = ?, updated_at = ?
	`, key, value, now, stamp, value, stamp)
	return err
}
