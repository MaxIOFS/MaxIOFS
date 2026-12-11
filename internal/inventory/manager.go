package inventory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// The tables the manager keeps its configurations and reports in.
const (
	ConfigsTable = "bucket_inventory_configs"
	ReportsTable = "bucket_inventory_reports"
)

// ErrConfigNotFound: the bucket has no such inventory configuration.
var ErrConfigNotFound = errors.New("inventory configuration not found")

// ErrTooManyConfigs: the bucket has an inventory configuration already.
var ErrTooManyConfigs = errors.New("the bucket has an inventory configuration already")

// ChangeObserver is told, once stored, of every change to a row of the
// inventory tables: the table, the row's ID, and whether it was deleted.
type ChangeObserver func(ctx context.Context, table, id string, deleted bool)

// Manager handles inventory configuration and report operations
type Manager struct {
	db       *sql.DB
	log      *logrus.Entry
	observer ChangeObserver
}

// SetChangeObserver sets who is told of every stored change.
func (m *Manager) SetChangeObserver(o ChangeObserver) {
	m.observer = o
}

func (m *Manager) changed(ctx context.Context, table, id string, deleted bool) {
	if m.observer != nil {
		m.observer(ctx, table, id, deleted)
	}
}

// NewManager creates a new inventory manager
func NewManager(db *sql.DB) *Manager {
	return &Manager{
		db:  db,
		log: logrus.WithField("component", "inventory_manager"),
	}
}

// CreateConfig creates a new inventory configuration
func (m *Manager) CreateConfig(ctx context.Context, config *InventoryConfig) error {
	if config.ID == "" {
		config.ID = uuid.New().String()
	}

	now := time.Now().Unix()
	config.CreatedAt = now
	config.UpdatedAt = now

	// Calculate next run time
	nextRun, err := CalculateNextRunTime(config.Frequency, config.ScheduleTime, nil)
	if err != nil {
		return fmt.Errorf("failed to calculate next run time: %w", err)
	}
	config.NextRunAt = &nextRun

	// Serialize included fields to JSON
	fieldsJSON, err := json.Marshal(config.IncludedFields)
	if err != nil {
		return fmt.Errorf("failed to marshal included fields: %w", err)
	}

	query := `
		INSERT INTO bucket_inventory_configs
		(id, bucket_name, tenant_id, enabled, frequency, format, destination_bucket,
		 destination_prefix, included_fields, schedule_time, last_run_at, next_run_at,
		 created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	_, err = m.db.ExecContext(ctx, query,
		config.ID, config.BucketName, nullString(config.TenantID), config.Enabled,
		config.Frequency, config.Format, config.DestinationBucket, config.DestinationPrefix,
		string(fieldsJSON), config.ScheduleTime, config.LastRunAt, config.NextRunAt,
		config.CreatedAt, config.UpdatedAt,
	)

	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed") {
		return ErrTooManyConfigs
	}
	if err != nil {
		return fmt.Errorf("failed to create inventory config: %w", err)
	}
	m.changed(ctx, ConfigsTable, config.ID, false)

	m.log.WithFields(logrus.Fields{
		"config_id": config.ID,
		"bucket":    config.BucketName,
	}).Info("Inventory configuration created")

	return nil
}

// GetConfig retrieves an inventory configuration by bucket name
func (m *Manager) GetConfig(ctx context.Context, bucketName, tenantID string) (*InventoryConfig, error) {
	query := `
		SELECT id, bucket_name, tenant_id, enabled, frequency, format, destination_bucket,
		       destination_prefix, included_fields, schedule_time, last_run_at, next_run_at,
		       created_at, updated_at
		FROM bucket_inventory_configs
		WHERE bucket_name = ? AND (tenant_id = ? OR (tenant_id IS NULL AND ? = ''))
	`

	var config InventoryConfig
	var fieldsJSON string
	var tenantIDVal sql.NullString

	err := m.db.QueryRowContext(ctx, query, bucketName, tenantID, tenantID).Scan(
		&config.ID, &config.BucketName, &tenantIDVal, &config.Enabled,
		&config.Frequency, &config.Format, &config.DestinationBucket, &config.DestinationPrefix,
		&fieldsJSON, &config.ScheduleTime, &config.LastRunAt, &config.NextRunAt,
		&config.CreatedAt, &config.UpdatedAt,
	)

	if err == sql.ErrNoRows {
		return nil, ErrConfigNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get inventory config: %w", err)
	}

	if tenantIDVal.Valid {
		config.TenantID = tenantIDVal.String
	}

	// Deserialize included fields
	if err := json.Unmarshal([]byte(fieldsJSON), &config.IncludedFields); err != nil {
		return nil, fmt.Errorf("failed to unmarshal included fields: %w", err)
	}

	return &config, nil
}

// UpdateConfig updates an existing inventory configuration
func (m *Manager) UpdateConfig(ctx context.Context, config *InventoryConfig) error {
	config.UpdatedAt = time.Now().Unix()

	// The next report runs at the schedule last set, changed before the first
	// report or after one.
	nextRun, err := CalculateNextRunTime(config.Frequency, config.ScheduleTime, config.LastRunAt)
	if err != nil {
		return fmt.Errorf("failed to calculate next run time: %w", err)
	}
	config.NextRunAt = &nextRun

	// Serialize included fields to JSON
	fieldsJSON, err := json.Marshal(config.IncludedFields)
	if err != nil {
		return fmt.Errorf("failed to marshal included fields: %w", err)
	}

	query := `
		UPDATE bucket_inventory_configs
		SET enabled = ?, frequency = ?, format = ?, destination_bucket = ?,
		    destination_prefix = ?, included_fields = ?, schedule_time = ?,
		    last_run_at = ?, next_run_at = ?, updated_at = ?
		WHERE id = ?
	`

	result, err := m.db.ExecContext(ctx, query,
		config.Enabled, config.Frequency, config.Format, config.DestinationBucket,
		config.DestinationPrefix, string(fieldsJSON), config.ScheduleTime,
		config.LastRunAt, config.NextRunAt, config.UpdatedAt, config.ID,
	)

	if err != nil {
		return fmt.Errorf("failed to update inventory config: %w", err)
	}

	rows, _ := result.RowsAffected()
	if rows == 0 {
		return ErrConfigNotFound
	}
	m.changed(ctx, ConfigsTable, config.ID, false)

	m.log.WithFields(logrus.Fields{
		"config_id": config.ID,
		"bucket":    config.BucketName,
	}).Info("Inventory configuration updated")

	return nil
}

// DeleteConfig deletes an inventory configuration
func (m *Manager) DeleteConfig(ctx context.Context, bucketName, tenantID string) error {
	deleted, err := m.DeleteBucketConfigs(ctx, bucketName, tenantID)
	if err != nil {
		return err
	}
	if deleted == 0 {
		return ErrConfigNotFound
	}

	m.log.WithField("bucket", bucketName).Info("Inventory configuration deleted")
	return nil
}

// DeleteBucketConfigs deletes every configuration of a bucket, and returns how
// many it deleted. Their reports go with them by the foreign key.
func (m *Manager) DeleteBucketConfigs(ctx context.Context, bucketName, tenantID string) (int, error) {
	ids, err := m.ids(ctx, `SELECT id FROM bucket_inventory_configs
		WHERE bucket_name = ? AND (tenant_id = ? OR (tenant_id IS NULL AND ? = ''))`, bucketName, tenantID, tenantID)
	if err != nil {
		return 0, fmt.Errorf("failed to delete inventory config: %w", err)
	}
	for _, id := range ids {
		if _, err := m.db.ExecContext(ctx, `DELETE FROM bucket_inventory_configs WHERE id = ?`, id); err != nil {
			return 0, fmt.Errorf("failed to delete inventory config: %w", err)
		}
		m.changed(ctx, ConfigsTable, id, true)
	}
	return len(ids), nil
}

// ListReadyConfigs returns all enabled configurations that are ready to run
func (m *Manager) ListReadyConfigs(ctx context.Context) ([]*InventoryConfig, error) {
	now := time.Now().Unix()

	query := `
		SELECT id, bucket_name, tenant_id, enabled, frequency, format, destination_bucket,
		       destination_prefix, included_fields, schedule_time, last_run_at, next_run_at,
		       created_at, updated_at
		FROM bucket_inventory_configs
		WHERE enabled = 1 AND next_run_at <= ?
	`

	rows, err := m.db.QueryContext(ctx, query, now)
	if err != nil {
		return nil, fmt.Errorf("failed to list ready configs: %w", err)
	}
	defer rows.Close()

	var configs []*InventoryConfig
	for rows.Next() {
		var config InventoryConfig
		var fieldsJSON string
		var tenantIDVal sql.NullString

		err := rows.Scan(
			&config.ID, &config.BucketName, &tenantIDVal, &config.Enabled,
			&config.Frequency, &config.Format, &config.DestinationBucket, &config.DestinationPrefix,
			&fieldsJSON, &config.ScheduleTime, &config.LastRunAt, &config.NextRunAt,
			&config.CreatedAt, &config.UpdatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan config: %w", err)
		}

		if tenantIDVal.Valid {
			config.TenantID = tenantIDVal.String
		}

		// Deserialize included fields
		if err := json.Unmarshal([]byte(fieldsJSON), &config.IncludedFields); err != nil {
			m.log.WithError(err).Warn("Failed to unmarshal included fields, using defaults")
			config.IncludedFields = DefaultIncludedFields()
		}

		configs = append(configs, &config)
	}

	return configs, nil
}

// CreateReport creates a new inventory report record
func (m *Manager) CreateReport(ctx context.Context, report *InventoryReport) error {
	if report.ID == "" {
		report.ID = uuid.New().String()
	}

	report.CreatedAt = time.Now().Unix()
	if report.Status == "" {
		report.Status = "pending"
	}

	query := `
		INSERT INTO bucket_inventory_reports
		(id, config_id, bucket_name, report_path, object_count, total_size,
		 status, started_at, completed_at, error_message, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	_, err := m.db.ExecContext(ctx, query,
		report.ID, report.ConfigID, report.BucketName, report.ReportPath,
		report.ObjectCount, report.TotalSize, report.Status,
		report.StartedAt, report.CompletedAt, report.ErrorMessage, report.CreatedAt,
	)

	if err != nil {
		return fmt.Errorf("failed to create inventory report: %w", err)
	}
	m.changed(ctx, ReportsTable, report.ID, false)

	m.trimReports(ctx, report.BucketName)
	return nil
}

// ids returns the ids query selects.
func (m *Manager) ids(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := m.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// reportsKeptPerBucket bounds the history a bucket accumulates. The worker
// writes one report an hour, so without a bound the table grows for as long
// as the deployment lives.
const reportsKeptPerBucket = 20

func (m *Manager) trimReports(ctx context.Context, bucketName string) {
	ids, err := m.ids(ctx, `
		SELECT id FROM bucket_inventory_reports
		WHERE bucket_name = ?
		AND id NOT IN (
			SELECT id FROM bucket_inventory_reports
			WHERE bucket_name = ?
			-- created_at is a whole second, so several reports share one: the
			-- rowid breaks the tie toward whatever was written last.
			ORDER BY created_at DESC, rowid DESC
			LIMIT ?
		)
	`, bucketName, bucketName, reportsKeptPerBucket)
	if err != nil {
		logrus.WithError(err).WithField("bucket", bucketName).
			Warn("Could not trim the inventory report history")
		return
	}
	for _, id := range ids {
		if _, err := m.db.ExecContext(ctx, `DELETE FROM bucket_inventory_reports WHERE id = ?`, id); err != nil {
			logrus.WithError(err).WithField("bucket", bucketName).
				Warn("Could not trim the inventory report history")
			return
		}
		m.changed(ctx, ReportsTable, id, true)
	}
}

// UpdateReport updates an inventory report
func (m *Manager) UpdateReport(ctx context.Context, report *InventoryReport) error {
	query := `
		UPDATE bucket_inventory_reports
		SET report_path = ?, object_count = ?, total_size = ?, status = ?,
		    started_at = ?, completed_at = ?, error_message = ?
		WHERE id = ?
	`

	result, err := m.db.ExecContext(ctx, query,
		report.ReportPath, report.ObjectCount, report.TotalSize, report.Status,
		report.StartedAt, report.CompletedAt, report.ErrorMessage, report.ID,
	)

	if err != nil {
		return fmt.Errorf("failed to update inventory report: %w", err)
	}

	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("inventory report not found")
	}
	m.changed(ctx, ReportsTable, report.ID, false)

	return nil
}

// ListReports lists inventory reports for a bucket with pagination
func (m *Manager) ListReports(ctx context.Context, bucketName, tenantID string, limit, offset int) ([]*InventoryReport, error) {
	query := `
		SELECT r.id, r.config_id, r.bucket_name, r.report_path, r.object_count, r.total_size,
		       r.status, r.started_at, r.completed_at, r.error_message, r.created_at
		FROM bucket_inventory_reports r
		INNER JOIN bucket_inventory_configs c ON r.config_id = c.id
		WHERE r.bucket_name = ? AND (c.tenant_id = ? OR (c.tenant_id IS NULL AND ? = ''))
		ORDER BY r.created_at DESC
		LIMIT ? OFFSET ?
	`

	rows, err := m.db.QueryContext(ctx, query, bucketName, tenantID, tenantID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("failed to list reports: %w", err)
	}
	defer rows.Close()

	var reports []*InventoryReport
	for rows.Next() {
		var report InventoryReport
		var errorMsg sql.NullString

		err := rows.Scan(
			&report.ID, &report.ConfigID, &report.BucketName, &report.ReportPath,
			&report.ObjectCount, &report.TotalSize, &report.Status,
			&report.StartedAt, &report.CompletedAt, &errorMsg, &report.CreatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan report: %w", err)
		}

		if errorMsg.Valid {
			report.ErrorMessage = &errorMsg.String
		}

		reports = append(reports, &report)
	}

	return reports, nil
}

// nullString returns nil for empty strings, otherwise returns the string
func nullString(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// scanConfig scans a single row into an InventoryConfig.
// Used by both GetConfig and GetConfigByID to avoid duplication.
func (m *Manager) scanConfig(row interface {
	Scan(dest ...interface{}) error
}) (*InventoryConfig, error) {
	var config InventoryConfig
	var fieldsJSON string
	var tenantIDVal sql.NullString

	err := row.Scan(
		&config.ID, &config.BucketName, &tenantIDVal, &config.Enabled,
		&config.Frequency, &config.Format, &config.DestinationBucket, &config.DestinationPrefix,
		&fieldsJSON, &config.ScheduleTime, &config.LastRunAt, &config.NextRunAt,
		&config.CreatedAt, &config.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if tenantIDVal.Valid {
		config.TenantID = tenantIDVal.String
	}
	if err := json.Unmarshal([]byte(fieldsJSON), &config.IncludedFields); err != nil {
		return nil, fmt.Errorf("failed to unmarshal included fields: %w", err)
	}
	return &config, nil
}

const selectConfigCols = `
	SELECT id, bucket_name, tenant_id, enabled, frequency, format, destination_bucket,
	       destination_prefix, included_fields, schedule_time, last_run_at, next_run_at,
	       created_at, updated_at
	FROM bucket_inventory_configs`

// s3RowID is the row that keeps the configuration the S3 API calls id in a
// bucket: two buckets may call theirs the same.
func s3RowID(bucketName, tenantID, id string) string {
	return tenantID + "/" + bucketName + "/" + id
}

// S3ID is the id the S3 API knows a configuration by.
func (c *InventoryConfig) S3ID() string {
	return strings.TrimPrefix(c.ID, s3RowID(c.BucketName, c.TenantID, ""))
}

// GetConfigByID retrieves the configuration the S3 API calls id in a bucket:
// one it made, or one of the console, whose row has that id.
func (m *Manager) GetConfigByID(ctx context.Context, bucketName, tenantID, id string) (*InventoryConfig, error) {
	query := selectConfigCols + `
		WHERE id IN (?, ?) AND bucket_name = ? AND (tenant_id = ? OR (tenant_id IS NULL AND ? = ''))`
	config, err := m.scanConfig(m.db.QueryRowContext(ctx, query,
		s3RowID(bucketName, tenantID, id), id, bucketName, tenantID, tenantID))
	if err == sql.ErrNoRows {
		return nil, ErrConfigNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get inventory config by ID: %w", err)
	}
	return config, nil
}

// ListConfigsByBucket lists all inventory configurations for a bucket.
func (m *Manager) ListConfigsByBucket(ctx context.Context, bucketName, tenantID string) ([]*InventoryConfig, error) {
	query := selectConfigCols + `
		WHERE bucket_name = ? AND (tenant_id = ? OR (tenant_id IS NULL AND ? = ''))
		ORDER BY created_at`

	rows, err := m.db.QueryContext(ctx, query, bucketName, tenantID, tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to list inventory configs: %w", err)
	}
	defer rows.Close()

	var configs []*InventoryConfig
	for rows.Next() {
		config, err := m.scanConfig(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan config: %w", err)
		}
		configs = append(configs, config)
	}
	return configs, nil
}

// UpsertConfigByID creates or updates the configuration the S3 API calls
// config.ID in its bucket.
func (m *Manager) UpsertConfigByID(ctx context.Context, config *InventoryConfig) error {
	stored, err := m.GetConfigByID(ctx, config.BucketName, config.TenantID, config.ID)
	if errors.Is(err, ErrConfigNotFound) {
		config.ID = s3RowID(config.BucketName, config.TenantID, config.ID)
		return m.CreateConfig(ctx, config)
	}
	if err != nil {
		return err
	}
	config.ID, config.LastRunAt = stored.ID, stored.LastRunAt
	return m.UpdateConfig(ctx, config)
}

// DeleteConfigByID deletes the configuration the S3 API calls id in a bucket.
func (m *Manager) DeleteConfigByID(ctx context.Context, bucketName, tenantID, id string) error {
	config, err := m.GetConfigByID(ctx, bucketName, tenantID, id)
	if err != nil {
		return err
	}
	if _, err := m.db.ExecContext(ctx, `DELETE FROM bucket_inventory_configs WHERE id = ?`, config.ID); err != nil {
		return fmt.Errorf("failed to delete inventory config: %w", err)
	}
	m.changed(ctx, ConfigsTable, config.ID, true)
	m.log.WithField("config_id", config.ID).Info("Inventory configuration deleted by ID")
	return nil
}
