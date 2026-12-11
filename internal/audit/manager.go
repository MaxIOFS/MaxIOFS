package audit

import (
	"context"
	"time"

	"github.com/maxiofs/maxiofs/internal/bgwork"
	"github.com/sirupsen/logrus"
)

// SettingsManager is the subset of settings.Manager used by the audit package.
type SettingsManager interface {
	GetBool(key string) (bool, error)
	GetInt(key string) (int, error)
}

// Manager handles audit logging operations
type Manager struct {
	store           Store
	logger          *logrus.Logger
	settingsManager SettingsManager
	observe         bgwork.TaskObserver
}

// SetTaskObserver sets what is told of each retention cleanup. Set before
// StartRetentionJob.
func (m *Manager) SetTaskObserver(observe bgwork.TaskObserver) {
	m.observe = observe
}

// NewManager creates a new audit manager
func NewManager(store Store, logger *logrus.Logger) *Manager {
	return &Manager{
		store:  store,
		logger: logger,
	}
}

// SetSettingsManager wires the settings manager for dynamic configuration.
func (m *Manager) SetSettingsManager(sm SettingsManager) {
	m.settingsManager = sm
}

type clientIPKey struct{}

// WithClientIP keeps in ctx the address a request came from, for the events
// recorded with it.
func WithClientIP(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, clientIPKey{}, ip)
}

// LogEvent records an audit event
// This is the main entry point for logging audit events from across the application
func (m *Manager) LogEvent(ctx context.Context, event *AuditEvent) error {
	if event == nil {
		m.logger.Warn("Attempted to log nil audit event")
		return nil
	}
	if !m.audited(event) {
		return nil
	}
	if event.IPAddress == "" {
		event.IPAddress, _ = ctx.Value(clientIPKey{}).(string)
	}
	if missing := missingField(event); missing != "" {
		m.logger.Warn("Audit event missing required " + missing + " field")
		return nil
	}

	if err := m.store.LogEvent(ctx, event); err != nil {
		m.logger.WithError(err).WithFields(logrus.Fields{
			"event_type": event.EventType,
			"user_id":    event.UserID,
			"action":     event.Action,
			"status":     event.Status,
		}).Error("Failed to log audit event")
		return err
	}

	// Emit at Info level with all fields so external logging targets (syslog/HTTP)
	// receive the full structured audit record via the DispatchHook.
	m.logger.WithFields(logFields(event)).Info("audit")
	return nil
}

// audited reports whether the settings keep event: the audit, and the audit
// of its kind (S3 object operations or the console's), not turned off.
func (m *Manager) audited(event *AuditEvent) bool {
	if m.settingsManager == nil {
		return true
	}
	kind := "audit.log_console_operations"
	if event.ResourceType == ResourceTypeObject {
		kind = "audit.log_s3_operations"
	}
	for _, key := range []string{"audit.enabled", kind} {
		if on, err := m.settingsManager.GetBool(key); err == nil && !on {
			return false
		}
	}
	return true
}

// missingField names the first field event requires and lacks, or is "".
func missingField(event *AuditEvent) string {
	for _, f := range []struct{ name, value string }{
		{"UserID", event.UserID}, {"EventType", event.EventType}, {"Action", event.Action}, {"Status", event.Status},
	} {
		if f.value == "" {
			return f.name
		}
	}
	return ""
}

// logFields are the fields of event in the log, its tenant and details when
// it has them.
func logFields(event *AuditEvent) logrus.Fields {
	fields := logrus.Fields{
		"audit":         true,
		"event_type":    event.EventType,
		"user_id":       event.UserID,
		"username":      event.Username,
		"action":        event.Action,
		"status":        event.Status,
		"resource_type": event.ResourceType,
		"resource_id":   event.ResourceID,
		"resource_name": event.ResourceName,
		"ip_address":    event.IPAddress,
		"user_agent":    event.UserAgent,
	}
	if event.TenantID != "" {
		fields["tenant_id"] = event.TenantID
	}
	if len(event.Details) > 0 {
		fields["details"] = event.Details
	}
	return fields
}

// GetLogs retrieves audit logs with filters (for global admin)
func (m *Manager) GetLogs(ctx context.Context, filters *AuditLogFilters) ([]*AuditLog, int, error) {
	if filters == nil {
		filters = &AuditLogFilters{}
	}

	// Set default pagination if not provided
	if filters.Page <= 0 {
		filters.Page = 1
	}
	if filters.PageSize <= 0 {
		filters.PageSize = 50 // Default page size
	}
	if filters.PageSize > 100 {
		filters.PageSize = 100 // Max page size
	}

	logs, total, err := m.store.GetLogs(ctx, filters)
	if err != nil {
		m.logger.WithError(err).Error("Failed to retrieve audit logs")
		return nil, 0, err
	}

	m.logger.WithFields(logrus.Fields{
		"total_logs": total,
		"page":       filters.Page,
		"page_size":  filters.PageSize,
	}).Debug("Retrieved audit logs")

	return logs, total, nil
}

// NewestLogs returns the n newest logs that match filters, and how many match.
// It takes any n: a cluster's log is paged once the newest of each node are
// merged.
func (m *Manager) NewestLogs(ctx context.Context, filters AuditLogFilters, n int) ([]*AuditLog, int, error) {
	filters.Page, filters.PageSize = 1, n
	return m.store.GetLogs(ctx, &filters)
}

// GetLogsByTenant retrieves logs for a specific tenant (for tenant admin)
func (m *Manager) GetLogsByTenant(ctx context.Context, tenantID string, filters *AuditLogFilters) ([]*AuditLog, int, error) {
	if tenantID == "" {
		m.logger.Warn("Attempted to get tenant logs with empty tenant ID")
		return nil, 0, nil
	}

	if filters == nil {
		filters = &AuditLogFilters{}
	}

	// Set default pagination if not provided
	if filters.Page <= 0 {
		filters.Page = 1
	}
	if filters.PageSize <= 0 {
		filters.PageSize = 50 // Default page size
	}
	if filters.PageSize > 100 {
		filters.PageSize = 100 // Max page size
	}

	logs, total, err := m.store.GetLogsByTenant(ctx, tenantID, filters)
	if err != nil {
		m.logger.WithError(err).WithField("tenant_id", tenantID).Error("Failed to retrieve tenant audit logs")
		return nil, 0, err
	}

	m.logger.WithFields(logrus.Fields{
		"tenant_id":  tenantID,
		"total_logs": total,
		"page":       filters.Page,
		"page_size":  filters.PageSize,
	}).Debug("Retrieved tenant audit logs")

	return logs, total, nil
}

// GetLogByID retrieves a single log entry
func (m *Manager) GetLogByID(ctx context.Context, id int64) (*AuditLog, error) {
	log, err := m.store.GetLogByID(ctx, id)
	if err != nil {
		m.logger.WithError(err).WithField("log_id", id).Error("Failed to retrieve audit log by ID")
		return nil, err
	}

	return log, nil
}

// PurgeLogs deletes logs older than specified days (maintenance)
func (m *Manager) PurgeLogs(ctx context.Context, olderThanDays int) (int, error) {
	if olderThanDays <= 0 {
		m.logger.Warn("Invalid retention days for purge operation")
		return 0, nil
	}

	count, err := m.store.PurgeLogs(ctx, olderThanDays)
	if err != nil {
		m.logger.WithError(err).WithField("retention_days", olderThanDays).Error("Failed to purge old audit logs")
		return 0, err
	}

	m.logger.WithFields(logrus.Fields{
		"deleted_count":  count,
		"retention_days": olderThanDays,
	}).Info("Successfully purged old audit logs")

	return count, nil
}

// StartRetentionJob starts a background job to automatically purge old logs.
// The retention period is read from the audit.retention_days setting on every run
// (hot-reload). Falls back to the supplied defaultDays if settings are unavailable.
func (m *Manager) StartRetentionJob(ctx context.Context, defaultDays int) {
	effective := defaultDays
	if effective <= 0 && m.settingsManager != nil {
		if v, err := m.settingsManager.GetInt("audit.retention_days"); err == nil && v > 0 {
			effective = v
		}
	}
	if effective <= 0 {
		m.logger.Info("Audit log retention disabled (retention_days <= 0)")
		return
	}

	m.logger.WithField("retention_days", effective).Info("Starting audit log retention job")

	go func() {
		ticker := time.NewTicker(24 * time.Hour) // Run once per day
		defer ticker.Stop()

		// Run immediately on startup
		m.retentionCleanupWithSettings(ctx, defaultDays)

		for {
			select {
			case <-ctx.Done():
				m.logger.Info("Stopping audit log retention job")
				return
			case <-ticker.C:
				m.retentionCleanupWithSettings(ctx, defaultDays)
			}
		}
	}()
}

// retentionCleanupWithSettings reads the current retention_days from settings (hot-reload)
// and runs a cleanup pass.
func (m *Manager) retentionCleanupWithSettings(ctx context.Context, fallbackDays int) {
	days := fallbackDays
	if m.settingsManager != nil {
		if v, err := m.settingsManager.GetInt("audit.retention_days"); err == nil && v > 0 {
			days = v
		}
	}
	_ = m.observe.Observe("audit_retention", func() error { return m.runRetentionCleanup(ctx, days) })
}

// runRetentionCleanup performs the actual cleanup operation
func (m *Manager) runRetentionCleanup(ctx context.Context, retentionDays int) error {
	m.logger.WithField("retention_days", retentionDays).Debug("Running audit log retention cleanup")

	count, err := m.PurgeLogs(ctx, retentionDays)
	if err != nil {
		m.logger.WithError(err).Error("Audit log retention cleanup failed")
		return err
	}

	if count > 0 {
		m.logger.WithFields(logrus.Fields{
			"deleted_count":  count,
			"retention_days": retentionDays,
		}).Info("Audit log retention cleanup completed")
	}
	return nil
}

// Flush blocks until all queued audit events have been committed to the store.
func (m *Manager) Flush() {
	if m.store != nil {
		m.store.Flush()
	}
}

// Close closes the audit manager and underlying store
func (m *Manager) Close() error {
	if m.store != nil {
		return m.store.Close()
	}
	return nil
}
