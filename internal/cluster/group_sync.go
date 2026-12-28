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
	"sort"
	"time"

	"github.com/sirupsen/logrus"
)

// GroupData represents a group plus its membership for synchronization.
type GroupData struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	DisplayName string   `json:"display_name"`
	Description string   `json:"description"`
	TenantID    string   `json:"tenant_id"`
	CreatedAt   int64    `json:"created_at"`
	UpdatedAt   int64    `json:"updated_at"`
	MemberIDs   []string `json:"member_ids"`
}

// GroupSyncManager handles automatic group synchronization between cluster nodes.
type GroupSyncManager struct {
	bgwork.Worker
	Before         func(context.Context) // sends what these rows refer to
	db             *sql.DB
	clusterManager *Manager
	proxyClient    *ProxyClient
	log            *logrus.Entry
}

// NewGroupSyncManager creates a new group sync manager.
func NewGroupSyncManager(db *sql.DB, clusterManager *Manager) *GroupSyncManager {
	return &GroupSyncManager{
		db:             db,
		clusterManager: clusterManager,
		proxyClient:    NewDynamicProxyClient(clusterManager.GetTLSConfig),
		log:            logrus.WithField("component", "group-sync"),
	}
}

// Start begins the group synchronization loop.
func (m *GroupSyncManager) Start(ctx context.Context) {

	// The loop always runs: each round looks at whether the cluster has
	// this sync on, a node that just joined before its settings arrive too.
	interval := SyncInterval(ctx, m.db, "group_sync_interval_seconds", m.log)
	m.log.WithField("interval_seconds", int(interval/time.Second)).Info("Starting group synchronization manager")
	m.Spawn(func() { m.syncLoop(ctx, interval) })
}

func (m *GroupSyncManager) syncLoop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	syncIfEnabled(ctx, m.db, "auto_group_sync_enabled", m.syncAllGroups)

	for {
		select {
		case <-ctx.Done():
			m.log.Info("Group sync loop stopped")
			return
		case <-m.Stopped():
			m.log.Info("Group sync loop stopped")
			return
		case <-ticker.C:
			syncIfEnabled(ctx, m.db, "auto_group_sync_enabled", m.syncAllGroups)
		}
	}
}

// syncAllGroups synchronizes all groups (and their members) to all healthy nodes.
func (m *GroupSyncManager) syncAllGroups(ctx context.Context) {
	if !m.clusterManager.IsClusterEnabled() {
		return
	}

	localNodeID, err := m.clusterManager.GetLocalNodeID(ctx)
	if err != nil {
		m.log.WithError(err).Error("Failed to get local node ID")
		return
	}

	nodes, err := m.clusterManager.GetHealthyNodes(ctx)
	if err != nil {
		m.log.WithError(err).Error("Failed to get healthy nodes")
		return
	}

	var targetNodes []*Node
	for _, node := range nodes {
		if node.ID != localNodeID {
			targetNodes = append(targetNodes, node)
		}
	}

	if len(targetNodes) == 0 {
		m.log.Debug("No target nodes for group synchronization")
		return
	}

	groups, err := m.listLocalGroups(ctx)
	if err != nil {
		m.log.WithError(err).Error("Failed to list local groups")
		return
	}

	m.log.WithFields(logrus.Fields{
		"group_count": len(groups),
		"node_count":  len(targetNodes),
	}).Debug("Starting group synchronization")

	for _, group := range groups {
		for _, node := range targetNodes {
			if err := m.syncGroupToNode(ctx, group, node, localNodeID); err != nil {
				m.log.WithFields(logrus.Fields{
					"group_id": group.ID,
					"name":     group.Name,
					"node_id":  node.ID,
					"error":    err,
				}).Warn("Failed to sync group to node")
			}
		}
	}

	m.syncDeletions(ctx, targetNodes, localNodeID)
}

func (m *GroupSyncManager) syncGroupToNode(ctx context.Context, group *GroupData, node *Node, sourceNodeID string) error {
	checksum := m.computeGroupChecksum(group)

	needsSync, err := m.needsSynchronization(ctx, group.ID, node.ID, checksum)
	if err != nil {
		return fmt.Errorf("failed to check sync status: %w", err)
	}
	if !needsSync {
		return nil
	}

	nodeToken, err := m.clusterManager.GetLocalNodeToken(ctx)
	if err != nil {
		return fmt.Errorf("failed to get node token: %w", err)
	}

	if err := m.sendGroupToNode(ctx, group, node, sourceNodeID, nodeToken); err != nil {
		return fmt.Errorf("failed to send group: %w", err)
	}

	if err := m.updateSyncStatus(ctx, group.ID, sourceNodeID, node.ID, checksum); err != nil {
		m.log.WithError(err).Warn("Failed to update group sync status")
	}

	m.log.WithFields(logrus.Fields{
		"group_id":  group.ID,
		"name":      group.Name,
		"node_id":   node.ID,
		"node_name": node.Name,
	}).Info("Group synchronized successfully")

	return nil
}

func (m *GroupSyncManager) sendGroupToNode(ctx context.Context, group *GroupData, node *Node, sourceNodeID, nodeToken string) error {
	payload, err := json.Marshal(group)
	if err != nil {
		return fmt.Errorf("failed to marshal group: %w", err)
	}

	url := fmt.Sprintf("%s/api/internal/cluster/group-sync", node.Endpoint)

	req, err := m.proxyClient.CreateAuthenticatedRequest(ctx, "POST", url, bytes.NewReader(payload), sourceNodeID, nodeToken)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.proxyClient.DoAuthenticatedRequest(req)
	if err != nil {
		return fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("unexpected status code %d: %s", resp.StatusCode, string(bodyBytes))
	}

	return nil
}

// listLocalGroups loads all groups and their member IDs from the local database.
func (m *GroupSyncManager) listLocalGroups(ctx context.Context) ([]*GroupData, error) {
	rows, err := m.db.QueryContext(ctx, `
		SELECT id, name, COALESCE(display_name, ''), COALESCE(description, ''),
		       COALESCE(tenant_id, ''), created_at, updated_at
		FROM groups
	`)
	if err != nil {
		return nil, fmt.Errorf("failed to query groups: %w", err)
	}
	defer rows.Close()

	var groups []*GroupData
	for rows.Next() {
		g := &GroupData{}
		if err := rows.Scan(&g.ID, &g.Name, &g.DisplayName, &g.Description, &g.TenantID, &g.CreatedAt, &g.UpdatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan group: %w", err)
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for _, g := range groups {
		members, err := m.loadGroupMemberIDs(ctx, g.ID)
		if err != nil {
			return nil, fmt.Errorf("failed to load members for group %s: %w", g.ID, err)
		}
		g.MemberIDs = members
	}

	return groups, nil
}

func (m *GroupSyncManager) loadGroupMemberIDs(ctx context.Context, groupID string) ([]string, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT user_id FROM group_members WHERE group_id = ?`, groupID)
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
	sort.Strings(ids)
	return ids, rows.Err()
}

// computeGroupChecksum builds a stable hash over the group fields and its sorted member set.
// Membership changes alone must trigger re-sync, so we include the sorted member IDs.
func (m *GroupSyncManager) computeGroupChecksum(g *GroupData) string {
	memberJoined := ""
	for _, id := range g.MemberIDs {
		memberJoined += id + ","
	}
	data := fmt.Sprintf("%s|%s|%s|%s|%d|%s",
		g.Name, g.DisplayName, g.Description, g.TenantID, g.UpdatedAt, memberJoined,
	)
	hash := sha256.Sum256([]byte(data))
	return hex.EncodeToString(hash[:])
}

func (m *GroupSyncManager) needsSynchronization(ctx context.Context, groupID, nodeID, checksum string) (bool, error) {
	var existing string
	err := m.db.QueryRowContext(ctx, `
		SELECT group_checksum FROM cluster_group_sync
		WHERE group_id = ? AND destination_node_id = ?
	`, groupID, nodeID).Scan(&existing)
	if err == sql.ErrNoRows {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return existing != checksum, nil
}

func (m *GroupSyncManager) updateSyncStatus(ctx context.Context, groupID, sourceNodeID, destNodeID, checksum string) error {
	now := time.Now().Unix()
	id := fmt.Sprintf("%s-%s", groupID, destNodeID)

	_, err := m.db.ExecContext(ctx, `
		INSERT INTO cluster_group_sync (id, group_id, source_node_id, destination_node_id, group_checksum, status, last_sync_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 'synced', ?, ?, ?)
		ON CONFLICT(group_id, destination_node_id) DO UPDATE SET
			group_checksum = excluded.group_checksum,
			last_sync_at = excluded.last_sync_at,
			updated_at = excluded.updated_at
	`, id, groupID, sourceNodeID, destNodeID, checksum, now, now, now)
	return err
}

// syncDeletions sends the group deletions to targetNodes.
func (m *GroupSyncManager) syncDeletions(ctx context.Context, targetNodes []*Node, localNodeID string) {
	deletionSync{
		db:             m.db,
		clusterManager: m.clusterManager,
		proxyClient:    m.proxyClient,
		log:            m.log,
		entityType:     EntityTypeGroup,
		noun:           "group",
		path:           "group-delete-sync",
		idField:        "group_id",
		taken:          m,
	}.run(ctx, targetNodes, localNodeID)
}

// TriggerSync runs a full group sync immediately in a goroutine.
func (m *GroupSyncManager) TriggerSync(ctx context.Context) {
	runDetached(&m.Worker, ctx, m.SyncNow)
}

// SyncNow sends the changed rows to every healthy node, after those they refer to.
func (m *GroupSyncManager) SyncNow(ctx context.Context) {
	syncAfter(ctx, m.Before, m.syncAllGroups)
}

// SyncToNode immediately pushes all local groups to the given node.
// Used to bootstrap a newly-joined node without waiting for the periodic ticker.
func (m *GroupSyncManager) SyncToNode(ctx context.Context, node *Node) {
	if !m.clusterManager.IsClusterEnabled() {
		return
	}

	localNodeID, err := m.clusterManager.GetLocalNodeID(ctx)
	if err != nil {
		m.log.WithError(err).Error("SyncToNode(groups): failed to get local node ID")
		return
	}

	groups, err := m.listLocalGroups(ctx)
	if err != nil {
		m.log.WithError(err).Error("SyncToNode(groups): failed to list local groups")
		return
	}

	for _, g := range groups {
		if err := m.syncGroupToNode(ctx, g, node, localNodeID); err != nil {
			m.log.WithFields(logrus.Fields{
				"group_id": g.ID,
				"node_id":  node.ID,
				"error":    err,
			}).Warn("SyncToNode(groups): failed to sync group")
		}
	}

	m.syncDeletions(ctx, []*Node{node}, localNodeID)

	m.log.WithFields(logrus.Fields{
		"group_count": len(groups),
		"node_id":     node.ID,
		"node_name":   node.Name,
	}).Info("Immediate group sync to new node completed")
}
