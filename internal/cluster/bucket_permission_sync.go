package cluster

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/maxiofs/maxiofs/internal/bgwork"
	"io"
	"net/http"
	"time"

	"github.com/sirupsen/logrus"
)

// BucketPermissionData represents bucket permission information to be synchronized
type BucketPermissionData struct {
	ID              string  `json:"id"`
	BucketName      string  `json:"bucket_name"`
	BucketTenantID  string  `json:"bucket_tenant_id"`
	UserID          *string `json:"user_id,omitempty"`
	TenantID        *string `json:"tenant_id,omitempty"`
	GroupID         *string `json:"group_id,omitempty"`
	PermissionLevel string  `json:"permission_level"`
	GrantedBy       string  `json:"granted_by"`
	GrantedAt       int64   `json:"granted_at"`
	ExpiresAt       *int64  `json:"expires_at,omitempty"`
}

// BucketPermissionSyncManager handles automatic bucket permission synchronization between cluster nodes
type BucketPermissionSyncManager struct {
	bgwork.Worker
	Before         func(context.Context) // sends what these rows refer to
	db             *sql.DB
	clusterManager *Manager
	proxyClient    *ProxyClient
	log            *logrus.Entry
}

// NewBucketPermissionSyncManager creates a new bucket permission sync manager
func NewBucketPermissionSyncManager(db *sql.DB, clusterManager *Manager) *BucketPermissionSyncManager {
	return &BucketPermissionSyncManager{
		db:             db,
		clusterManager: clusterManager,
		proxyClient:    NewDynamicProxyClient(clusterManager.GetTLSConfig),
		log:            logrus.WithField("component", "bucket-permission-sync"),
	}
}

// Start begins the bucket permission synchronization loop
func (m *BucketPermissionSyncManager) Start(ctx context.Context) {

	// Get sync interval from config
	// The loop always runs: each round looks at whether the cluster has
	// this sync on, a node that just joined before its settings arrive too.
	interval := SyncInterval(ctx, m.db, "bucket_permission_sync_interval_seconds", m.log)
	m.log.WithField("interval_seconds", int(interval/time.Second)).Info("Starting bucket permission synchronization manager")
	m.Spawn(func() { m.syncLoop(ctx, interval) })
}

// syncLoop runs the synchronization loop
func (m *BucketPermissionSyncManager) syncLoop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Run immediately on start
	syncIfEnabled(ctx, m.db, "auto_bucket_permission_sync_enabled", m.syncAllBucketPermissions)

	for {
		select {
		case <-ctx.Done():
			m.log.Info("Bucket permission sync loop stopped")
			return
		case <-m.Stopped():
			m.log.Info("Bucket permission sync loop stopped")
			return
		case <-ticker.C:
			syncIfEnabled(ctx, m.db, "auto_bucket_permission_sync_enabled", m.syncAllBucketPermissions)
		}
	}
}

// syncAllBucketPermissions synchronizes all bucket permissions to all healthy nodes
func (m *BucketPermissionSyncManager) syncAllBucketPermissions(ctx context.Context) {
	// Check if cluster is enabled
	if !m.clusterManager.IsClusterEnabled() {
		return
	}

	// Get local node ID
	localNodeID, err := m.clusterManager.GetLocalNodeID(ctx)
	if err != nil {
		m.log.WithError(err).Error("Failed to get local node ID")
		return
	}

	// Get all healthy nodes (excluding self)
	nodes, err := m.clusterManager.GetHealthyNodes(ctx)
	if err != nil {
		m.log.WithError(err).Error("Failed to get healthy nodes")
		return
	}

	// Filter out local node
	var targetNodes []*Node
	for _, node := range nodes {
		if node.ID != localNodeID {
			targetNodes = append(targetNodes, node)
		}
	}

	if len(targetNodes) == 0 {
		m.log.Debug("No target nodes for bucket permission synchronization")
		return
	}

	// Get all bucket permissions from local database
	permissions, err := m.listLocalBucketPermissions(ctx)
	if err != nil {
		m.log.WithError(err).Error("Failed to list local bucket permissions")
		return
	}

	m.log.WithFields(logrus.Fields{
		"permission_count": len(permissions),
		"node_count":       len(targetNodes),
	}).Debug("Starting bucket permission synchronization")

	// Sync each permission to each target node
	for _, permission := range permissions {
		for _, node := range targetNodes {
			if err := m.syncPermissionToNode(ctx, permission, node, localNodeID); err != nil {
				m.log.WithFields(logrus.Fields{
					"permission_id": permission.ID,
					"bucket":        permission.BucketName,
					"node_id":       node.ID,
					"error":         err,
				}).Warn("Failed to sync bucket permission to node")
			}
		}
	}

	// Phase 2: Sync deletion tombstones
	m.syncDeletions(ctx, targetNodes, localNodeID)
}

// syncPermissionToNode synchronizes a single bucket permission to a target node
func (m *BucketPermissionSyncManager) syncPermissionToNode(ctx context.Context, permission *BucketPermissionData, node *Node, sourceNodeID string) error {
	// Compute checksum for permission data
	checksum := m.computePermissionChecksum(permission)

	// Check if permission is already synced with same checksum
	needsSync, err := m.needsSynchronization(ctx, permission.ID, node.ID, checksum)
	if err != nil {
		return fmt.Errorf("failed to check sync status: %w", err)
	}

	if !needsSync {
		m.log.WithFields(logrus.Fields{
			"permission_id": permission.ID,
			"bucket":        permission.BucketName,
			"node_id":       node.ID,
		}).Debug("Bucket permission already synchronized, skipping")
		return nil
	}

	// Get node token for authentication
	nodeToken, err := m.clusterManager.GetLocalNodeToken(ctx)
	if err != nil {
		return fmt.Errorf("failed to get node token: %w", err)
	}

	// Send permission data to remote node
	if err := m.sendPermissionToNode(ctx, permission, node, sourceNodeID, nodeToken); err != nil {
		return fmt.Errorf("failed to send permission data: %w", err)
	}

	// Update sync status
	if err := m.updateSyncStatus(ctx, permission.ID, sourceNodeID, node.ID, checksum); err != nil {
		m.log.WithError(err).Warn("Failed to update sync status")
	}

	m.log.WithFields(logrus.Fields{
		"permission_id": permission.ID,
		"bucket":        permission.BucketName,
		"node_id":       node.ID,
		"node_name":     node.Name,
	}).Info("Bucket permission synchronized successfully")

	return nil
}

// sendPermissionToNode sends permission data to a target node via HMAC-authenticated request
func (m *BucketPermissionSyncManager) sendPermissionToNode(ctx context.Context, permission *BucketPermissionData, node *Node, sourceNodeID, nodeToken string) error {
	// Marshal permission data
	permissionData, err := json.Marshal(permission)
	if err != nil {
		return fmt.Errorf("failed to marshal permission data: %w", err)
	}

	// Build URL - reuse the existing endpoint from migration
	url := fmt.Sprintf("%s/api/internal/cluster/bucket-permission-sync", node.Endpoint)

	// Create authenticated request
	req, err := m.proxyClient.CreateAuthenticatedRequest(ctx, "POST", url, bytes.NewReader(permissionData), sourceNodeID, nodeToken)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	// Execute request
	resp, err := m.proxyClient.DoAuthenticatedRequest(req)
	if err != nil {
		return fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()

	// Check response
	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("unexpected status code %d: %s", resp.StatusCode, string(bodyBytes))
	}

	return nil
}

// listLocalBucketPermissions retrieves all bucket permissions from the local database
func (m *BucketPermissionSyncManager) listLocalBucketPermissions(ctx context.Context) ([]*BucketPermissionData, error) {
	query := `
		SELECT id, bucket_name, bucket_tenant_id, user_id, tenant_id, group_id, permission_level, granted_by, granted_at, expires_at
		FROM bucket_permissions
	`

	rows, err := m.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to query bucket permissions: %w", err)
	}
	defer rows.Close()

	var permissions []*BucketPermissionData
	for rows.Next() {
		permission := &BucketPermissionData{}
		var userID, tenantID, groupID sql.NullString
		var expiresAt sql.NullInt64

		err := rows.Scan(
			&permission.ID,
			&permission.BucketName,
			&permission.BucketTenantID,
			&userID,
			&tenantID,
			&groupID,
			&permission.PermissionLevel,
			&permission.GrantedBy,
			&permission.GrantedAt,
			&expiresAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan bucket permission: %w", err)
		}

		if userID.Valid {
			permission.UserID = &userID.String
		}
		if tenantID.Valid {
			permission.TenantID = &tenantID.String
		}
		if groupID.Valid {
			permission.GroupID = &groupID.String
		}
		if expiresAt.Valid {
			permission.ExpiresAt = &expiresAt.Int64
		}

		permissions = append(permissions, permission)
	}

	return permissions, nil
}

// computePermissionChecksum computes a checksum for permission data to detect changes
func (m *BucketPermissionSyncManager) computePermissionChecksum(permission *BucketPermissionData) string {
	// Create a string representation of relevant permission fields
	userID := ""
	if permission.UserID != nil {
		userID = *permission.UserID
	}
	tenantID := ""
	if permission.TenantID != nil {
		tenantID = *permission.TenantID
	}
	groupID := ""
	if permission.GroupID != nil {
		groupID = *permission.GroupID
	}
	expiresAt := int64(0)
	if permission.ExpiresAt != nil {
		expiresAt = *permission.ExpiresAt
	}

	data := fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s|%s|%d|%d",
		permission.ID,
		permission.BucketName,
		permission.BucketTenantID,
		userID,
		tenantID,
		groupID,
		permission.PermissionLevel,
		permission.GrantedBy,
		permission.GrantedAt,
		expiresAt,
	)

	hash := sha256.Sum256([]byte(data))
	return hex.EncodeToString(hash[:])
}

// needsSynchronization checks if a permission needs to be synced to a node
func (m *BucketPermissionSyncManager) needsSynchronization(ctx context.Context, permissionID, nodeID, checksum string) (bool, error) {
	query := `
		SELECT permission_checksum FROM cluster_bucket_permission_sync
		WHERE permission_id = ? AND destination_node_id = ?
	`

	var existingChecksum string
	err := m.db.QueryRowContext(ctx, query, permissionID, nodeID).Scan(&existingChecksum)
	if err == sql.ErrNoRows {
		return true, nil // Never synced before
	}
	if err != nil {
		return false, err
	}

	return existingChecksum != checksum, nil
}

// updateSyncStatus updates the bucket permission sync status in the database
func (m *BucketPermissionSyncManager) updateSyncStatus(ctx context.Context, permissionID, sourceNodeID, destNodeID, checksum string) error {
	now := time.Now().Unix()

	query := `
		INSERT INTO cluster_bucket_permission_sync (id, permission_id, source_node_id, destination_node_id, permission_checksum, status, last_sync_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 'synced', ?, ?, ?)
		ON CONFLICT(permission_id, destination_node_id) DO UPDATE SET
			permission_checksum = excluded.permission_checksum,
			last_sync_at = excluded.last_sync_at,
			updated_at = excluded.updated_at
	`

	id := fmt.Sprintf("%s-%s", permissionID, destNodeID)
	_, err := m.db.ExecContext(ctx, query, id, permissionID, sourceNodeID, destNodeID, checksum, now, now, now)
	return err
}

// syncDeletions sends the bucket permission deletions to targetNodes.
func (m *BucketPermissionSyncManager) syncDeletions(ctx context.Context, targetNodes []*Node, localNodeID string) {
	deletionSync{
		db:             m.db,
		clusterManager: m.clusterManager,
		proxyClient:    m.proxyClient,
		log:            m.log,
		entityType:     EntityTypeBucketPermission,
		noun:           "bucket permission",
		path:           "bucket-permission-delete-sync",
		idField:        "permission_id",
	}.run(ctx, targetNodes, localNodeID)
}

// Stop stops the bucket permission sync manager
// TriggerSync immediately runs a full bucket permission sync to all healthy nodes without
// waiting for the periodic ticker. Safe to call concurrently; runs in a goroutine.
func (m *BucketPermissionSyncManager) TriggerSync(ctx context.Context) {
	runDetached(&m.Worker, ctx, m.SyncNow)
}

// SyncNow sends the changed rows to every healthy node, after those they refer to.
func (m *BucketPermissionSyncManager) SyncNow(ctx context.Context) {
	syncAfter(ctx, m.Before, m.syncAllBucketPermissions)
}
