package cluster

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/sirupsen/logrus"
)

// Storage-pressure config keys + sane fallback defaults used when the cluster
// global config row is missing or malformed (first boot, manual deletion, etc.).
const (
	storagePressureThresholdKey       = "ha.storage_pressure_threshold_percent"
	storagePressureReleaseKey         = "ha.storage_pressure_release_percent"
	defaultStoragePressureThresholdPc = 90.0
	defaultStoragePressureReleasePc   = 85.0
)

// loadStoragePressureThresholds reads (threshold, release) from cluster_global_config.
// Falls back to defaults on missing/invalid values, and clamps release < threshold
// so a misconfiguration cannot disable the hysteresis loop.
func (m *Manager) loadStoragePressureThresholds(ctx context.Context) (float64, float64) {
	threshold := defaultStoragePressureThresholdPc
	release := defaultStoragePressureReleasePc
	if v, err := GetGlobalConfig(ctx, m.db, storagePressureThresholdKey); err == nil {
		if f, perr := strconv.ParseFloat(v, 64); perr == nil && f > 0 && f <= 100 {
			threshold = f
		}
	}
	if v, err := GetGlobalConfig(ctx, m.db, storagePressureReleaseKey); err == nil {
		if f, perr := strconv.ParseFloat(v, 64); perr == nil && f >= 0 && f <= 100 {
			release = f
		}
	}
	if release >= threshold {
		// Misconfiguration: collapse to default gap to keep hysteresis alive.
		release = threshold - 5
		if release < 0 {
			release = 0
		}
	}
	return threshold, release
}

// CheckNodeHealth performs a health check on a specific node
func (m *Manager) CheckNodeHealth(ctx context.Context, nodeID string) (*HealthStatus, error) {
	node, err := m.GetNode(ctx, nodeID)
	if err != nil {
		return nil, fmt.Errorf("failed to get node: %w", err)
	}
	result := m.performHealthCheck(node.Endpoint)
	threshold, release := m.loadStoragePressureThresholds(ctx)
	status, usagePct := probeStatus(node.HealthStatus, result, threshold, release)
	m.noteDrain(node, result)

	if staysDead(node, result) {
		// Still record the probe in history for visibility.
		_ = m.recordHealth(ctx, nodeID, HealthStatusDead, result)
		return &HealthStatus{
			NodeID: nodeID, Status: HealthStatusDead,
			LatencyMs: result.LatencyMs, LastCheck: time.Now(),
			ErrorMessage: result.ErrorMessage,
		}, nil
	}

	now := time.Now()
	if err := m.storeHealth(ctx, nodeID, status, result, now); err != nil {
		return nil, fmt.Errorf("failed to update node health: %w", err)
	}
	if status != node.HealthStatus {
		m.noteHealthChange()
	}
	if (&Node{HealthStatus: status}).InService() {
		m.catchUpReplica(ctx, nodeID)
	}
	if event := pressureEvent(node, status, usagePct, threshold); event != nil && m.storagePressureFn != nil {
		m.emitStoragePressure(*event)
	}
	if err := m.recordHealth(ctx, nodeID, status, result); err != nil {
		m.log.WithError(err).Warn("Failed to record health check history")
	}
	return &HealthStatus{
		NodeID:       nodeID,
		Status:       status,
		LatencyMs:    result.LatencyMs,
		LastCheck:    now,
		ErrorMessage: result.ErrorMessage,
	}, nil
}

// probeStatus is the health a probe gives a node that had health was, and its
// disk usage in percent. A full disk outweighs a slow answer: a slow node
// takes new data, one under storage pressure does not. A node under pressure
// stays so until its usage drops below release.
func probeStatus(was string, result *HealthCheckResult, threshold, release float64) (string, float64) {
	usagePct := 0.0
	if result.CapacityTotal > 0 {
		usagePct = float64(result.CapacityUsed) / float64(result.CapacityTotal) * 100
	}
	switch {
	case !result.Healthy:
		return HealthStatusUnavailable, usagePct
	case result.CapacityTotal > 0 && usagePct >= threshold,
		result.CapacityTotal > 0 && was == HealthStatusStoragePressure && usagePct >= release:
		return HealthStatusStoragePressure, usagePct
	case result.LatencyMs > 1000:
		return HealthStatusDegraded, usagePct
	}
	return HealthStatusHealthy, usagePct
}

// noteDrain records what a probe says of a drained node's move of its data.
func (m *Manager) noteDrain(node *Node, result *HealthCheckResult) {
	if !node.Drained {
		return
	}
	m.noteDrainDone(node.ID, result.DrainDone)
	if result.Healthy {
		m.noteDrainProgress(node.ID, result.Drain)
	}
}

// staysDead reports whether a node dead by this node's own probes stays dead.
// It is back in service once it answers again, and is caught up from its
// first missed write; a drained node stays dead.
func staysDead(node *Node, result *HealthCheckResult) bool {
	return node.HealthStatus == HealthStatusDead && (node.Drained || !result.Healthy)
}

// storeHealth records what a probe found of a node. A probe that gives no
// capacity keeps the last one; an outage starts at the first failed probe.
func (m *Manager) storeHealth(ctx context.Context, nodeID, status string, result *HealthCheckResult, now time.Time) error {
	var err error
	switch {
	case !result.Healthy:
		_, err = m.db.ExecContext(ctx, `
			UPDATE cluster_nodes
			SET health_status = ?, last_health_check = ?, latency_ms = ?, updated_at = ?,
			    unavailable_since = COALESCE(unavailable_since, ?)
			WHERE id = ?
		`, status, now, result.LatencyMs, now, now, nodeID)
	case result.CapacityTotal > 0:
		_, err = m.db.ExecContext(ctx, `
			UPDATE cluster_nodes
			SET health_status = ?, last_health_check = ?, last_seen = ?, latency_ms = ?,
			    capacity_total = ?, capacity_used = ?, bucket_count = ?, updated_at = ?,
			    unavailable_since = NULL
			WHERE id = ?
		`, status, now, now, result.LatencyMs, result.CapacityTotal, result.CapacityUsed, result.BucketCount, now, nodeID)
	default:
		_, err = m.db.ExecContext(ctx, `
			UPDATE cluster_nodes
			SET health_status = ?, last_health_check = ?, last_seen = ?, latency_ms = ?,
			    bucket_count = ?, updated_at = ?, unavailable_since = NULL
			WHERE id = ?
		`, status, now, now, result.LatencyMs, result.BucketCount, now, nodeID)
	}
	return err
}

// pressureEvent is the event of a node going into or out of storage pressure;
// nil when it did neither.
func pressureEvent(node *Node, status string, usagePct, threshold float64) *StoragePressureEvent {
	under := status == HealthStatusStoragePressure
	if under == (node.HealthStatus == HealthStatusStoragePressure) {
		return nil
	}
	kind := "node_storage_pressure"
	if !under {
		kind = "node_storage_pressure_resolved"
	}
	return &StoragePressureEvent{
		NodeID: node.ID, NodeName: node.Name, Kind: kind,
		UsagePercent: usagePct, ThresholdPercent: threshold,
	}
}

// recordHealth adds a probe to the node's health history.
func (m *Manager) recordHealth(ctx context.Context, nodeID, status string, result *HealthCheckResult) error {
	_, err := m.db.ExecContext(ctx, `
		INSERT INTO cluster_health_history (node_id, health_status, latency_ms, error_message)
		VALUES (?, ?, ?, ?)
	`, nodeID, status, result.LatencyMs, result.ErrorMessage)
	return err
}

// emitStoragePressure calls the emitter inline; the emitter contract forbids
// blocking. The recover keeps a faulty one from killing the health check.
func (m *Manager) emitStoragePressure(ev StoragePressureEvent) {
	defer func() {
		if r := recover(); r != nil {
			logrus.WithField("panic", r).Error("storage pressure callback panicked")
		}
	}()
	m.storagePressureFn(ev)
}

// performHealthCheck performs an HTTP health check on the given endpoint.
// healthClient returns the shared client used to probe nodes, rebuilding it
// only when the cluster TLS configuration has changed.
func (m *Manager) healthClient() *http.Client {
	current := m.tlsConfig.Load()

	m.healthClientMu.Lock()
	defer m.healthClientMu.Unlock()

	if m.healthHTTPClient == nil || m.healthClientTLS != current {
		if m.healthHTTPClient != nil {
			m.healthHTTPClient.CloseIdleConnections()
		}
		transport := &http.Transport{
			MaxIdleConns:        10,
			MaxIdleConnsPerHost: 2,
			IdleConnTimeout:     90 * time.Second,
		}
		if current != nil {
			transport.TLSClientConfig = current.Clone()
		}
		m.healthHTTPClient = &http.Client{Timeout: 5 * time.Second, Transport: transport}
		m.healthClientTLS = current
	}
	return m.healthHTTPClient
}

// It also reads capacity_total and capacity_used from the health response
// so that node storage stats are kept current in the cluster DB.
func (m *Manager) performHealthCheck(endpoint string) *HealthCheckResult {
	start := time.Now()

	client := m.healthClient()

	// Perform GET request to /health endpoint
	healthURL := fmt.Sprintf("%s/health", endpoint)
	resp, err := client.Get(healthURL)
	if err != nil {
		return &HealthCheckResult{
			Healthy:      false,
			LatencyMs:    int(time.Since(start).Milliseconds()),
			ErrorMessage: err.Error(),
		}
	}
	defer resp.Body.Close()

	latency := int(time.Since(start).Milliseconds())

	if resp.StatusCode != http.StatusOK {
		return &HealthCheckResult{
			Healthy:      false,
			LatencyMs:    latency,
			ErrorMessage: fmt.Sprintf("unexpected status code: %d", resp.StatusCode),
		}
	}

	// Parse capacity and bucket count from the health response (best-effort, flat JSON).
	var body struct {
		CapacityTotal uint64         `json:"capacity_total"`
		CapacityUsed  uint64         `json:"capacity_used"`
		BucketCount   int            `json:"bucket_count"`
		DrainDone     bool           `json:"drain_done"`
		Drain         *DrainProgress `json:"drain"`
	}
	result := &HealthCheckResult{Healthy: true, LatencyMs: latency}
	if err := json.NewDecoder(resp.Body).Decode(&body); err == nil {
		result.CapacityTotal = int64(body.CapacityTotal)
		result.CapacityUsed = int64(body.CapacityUsed)
		result.BucketCount = body.BucketCount
		result.DrainDone = body.DrainDone
		result.Drain = body.Drain
	}
	return result
}

// StartHealthChecker starts the background health checker
func (m *Manager) StartHealthChecker(ctx context.Context) {
	m.log.WithField("interval", m.healthCheckInterval).Info("Starting health checker")

	// The nodes are checked at once: a node that joins holds the others as
	// unknown, and one that restarts holds them as they were.
	m.performHealthChecks(ctx)
	ticker := time.NewTicker(m.healthCheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			m.log.Info("Health checker stopped due to context cancellation")
			return
		case <-m.Stopped():
			m.log.Info("Health checker stopped")
			return
		case <-ticker.C:
			m.performHealthChecks(ctx)
		}
	}
}

// performHealthChecks checks health of all nodes
func (m *Manager) performHealthChecks(ctx context.Context) {
	nodes, err := m.ListNodes(ctx)
	if err != nil {
		m.log.WithError(err).Error("Failed to list nodes for health check")
		return
	}

	if len(nodes) == 0 {
		return
	}

	m.log.WithField("node_count", len(nodes)).Debug("Performing health checks")

	for _, node := range nodes {
		// Create a timeout context for each health check
		checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)

		_, err := m.CheckNodeHealth(checkCtx, node.ID)
		if err != nil {
			m.log.WithFields(logrus.Fields{
				"node_id":   node.ID,
				"node_name": node.Name,
				"error":     err,
			}).Warn("Health check failed")
		}

		cancel()
	}
}

// CheckUnknownNodes checks now the nodes whose health this node has not
// checked, as those it learned from another node or when it joined: until it
// knows, it gives them no data and reads none of their copies or shards, and
// the periodic check can be half a minute away.
func (m *Manager) CheckUnknownNodes(ctx context.Context) {
	nodes, err := m.ListNodes(ctx)
	if err != nil {
		m.log.WithError(err).Warn("Failed to list nodes to check the unknown ones")
		return
	}
	for _, node := range nodes {
		if node.HealthStatus != HealthStatusUnknown {
			continue
		}
		checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if _, err := m.CheckNodeHealth(checkCtx, node.ID); err != nil {
			m.log.WithError(err).WithField("node_id", node.ID).Warn("Health check of a node not checked yet failed")
		}
		cancel()
	}
}

// noteMissedWrites records that the given nodes, or when none are given every
// node that is neither local, healthy nor dead, missed a write made at
// modified. The earliest miss is kept until the node is caught up.
func (m *Manager) noteMissedWrites(ctx context.Context, localID string, modified time.Time, nodeIDs ...string) {
	const earliest = `UPDATE cluster_nodes SET replica_missed_since = CASE
		WHEN replica_missed_since IS NULL OR replica_missed_since > ? THEN ?
		ELSE replica_missed_since END `
	since := modified.Unix()
	ctx = context.WithoutCancel(ctx)
	var err error
	if len(nodeIDs) == 0 {
		_, err = m.db.ExecContext(ctx, earliest+`WHERE id != ? AND health_status NOT IN (?, ?, ?, ?)`,
			since, since, localID, HealthStatusHealthy, HealthStatusDegraded, HealthStatusStoragePressure, HealthStatusDead)
	}
	for _, id := range nodeIDs {
		_, idErr := m.db.ExecContext(ctx, earliest+`WHERE id = ?`, since, since, id)
		err = errors.Join(err, idErr)
	}
	if err != nil {
		m.log.WithError(err).Warn("Failed to record a missed replica write")
	}
}

// catchUpReplica takes the node's record of missed writes, if any, and hands
// it to the OnReplicaBack hook. The record is cleared only if it did not change
// since it was read: an earlier miss recorded meanwhile stays for the next check.
// Until the catch-up ends (CatchUpEnded) the node keeps the time it began from,
// so the deletions it is to be sent are not forgotten meanwhile.
func (m *Manager) catchUpReplica(ctx context.Context, nodeID string) {
	fn := m.replicaCaughtUp.Load()
	if fn == nil {
		return
	}
	var since sql.NullInt64
	err := m.db.QueryRowContext(ctx,
		`SELECT replica_missed_since FROM cluster_nodes WHERE id = ?`, nodeID).Scan(&since)
	if err != nil || !since.Valid {
		return
	}
	res, err := m.db.ExecContext(ctx,
		`UPDATE cluster_nodes SET replica_missed_since = NULL,
			replica_catchup_since = MIN(COALESCE(replica_catchup_since, ?), ?)
		WHERE id = ? AND replica_missed_since = ?`,
		since.Int64, since.Int64, nodeID, since.Int64)
	if err != nil {
		m.log.WithError(err).WithField("node_id", nodeID).Warn("Failed to clear missed replica writes")
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return
	}
	(*fn)(nodeID, time.Unix(since.Int64, 0))
}

// resumeCatchUps notes again the writes of the catch-ups a restart cut short:
// the next health check starts them anew.
func (m *Manager) resumeCatchUps(ctx context.Context) {
	if _, err := m.db.ExecContext(ctx, `UPDATE cluster_nodes
		SET replica_missed_since = MIN(COALESCE(replica_missed_since, replica_catchup_since), replica_catchup_since)
		WHERE replica_catchup_since IS NOT NULL`); err != nil {
		m.log.WithError(err).Warn("Failed to resume the catch-ups a restart cut short")
	}
}

// CatchUpEnded records that the node has everything written since since
// (unix seconds): a catch-up begun at or after that time is over.
func (m *Manager) CatchUpEnded(ctx context.Context, nodeID string, since int64) {
	if _, err := m.db.ExecContext(ctx,
		`UPDATE cluster_nodes SET replica_catchup_since = NULL WHERE id = ? AND replica_catchup_since >= ?`,
		nodeID, since); err != nil {
		m.log.WithError(err).WithField("node_id", nodeID).Warn("Failed to record the end of a catch-up")
	}
}

// oldestUnsentChange is the earliest time (unix seconds) from which a member
// of the cluster may lack this node's changes: its first missed write, or the
// start of a catch-up that has not ended. ok is false when no member lacks any.
func oldestUnsentChange(ctx context.Context, db *sql.DB) (since int64, ok bool) {
	var oldest sql.NullInt64
	err := db.QueryRowContext(ctx, `
		SELECT MIN(t) FROM (
			SELECT replica_missed_since AS t FROM cluster_nodes
			WHERE replica_missed_since IS NOT NULL AND id NOT IN (SELECT node_id FROM cluster_config)
			UNION ALL
			SELECT replica_catchup_since FROM cluster_nodes
			WHERE replica_catchup_since IS NOT NULL AND id NOT IN (SELECT node_id FROM cluster_config)
		)`).Scan(&oldest)
	if err != nil || !oldest.Valid {
		return 0, false
	}
	return oldest.Int64, true
}

// CleanupHealthHistory removes old health check history entries
func (m *Manager) CleanupHealthHistory(ctx context.Context, retentionDays int) error {
	cutoffTime := time.Now().AddDate(0, 0, -retentionDays)

	result, err := m.db.ExecContext(ctx, `
		DELETE FROM cluster_health_history
		WHERE timestamp < ?
	`, cutoffTime)
	if err != nil {
		return fmt.Errorf("failed to cleanup health history: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected > 0 {
		m.log.WithFields(logrus.Fields{
			"rows_deleted":   rowsAffected,
			"retention_days": retentionDays,
		}).Info("Cleaned up old health check history")
	}

	return nil
}
