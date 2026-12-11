package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/maxiofs/maxiofs/internal/bgwork"
	"io"
	"net/http"
	"time"

	"github.com/sirupsen/logrus"
)

// STSSessionData is a session as it travels between nodes. The secret is the
// encrypted form stored in the database; nodes share the JWT secret it is
// derived from, exactly as they already do for permanent access keys.
type STSSessionData struct {
	TempAccessKeyID string `json:"temp_access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	SessionToken    string `json:"session_token"`
	UserID          string `json:"user_id"`
	SessionPolicy   string `json:"session_policy,omitempty"`

	RoleARN         string `json:"role_arn,omitempty"`
	RoleSessionName string `json:"role_session_name,omitempty"`
	PolicyMode      string `json:"policy_mode,omitempty"`

	CreatedAt int64 `json:"created_at"`
	ExpiresAt int64 `json:"expires_at"`
}

// STSSessionSyncPayload is the batch body sent to each peer.
type STSSessionSyncPayload struct {
	Sessions  []*STSSessionData `json:"sessions"`
	Deletions []string          `json:"deletions"`
	// DeletedAt is when each deletion was made (unix seconds), by ID.
	DeletedAt map[string]int64 `json:"deleted_at,omitempty"`
}

// STSSessionSyncManager replicates temporary credentials across cluster nodes.
type STSSessionSyncManager struct {
	bgwork.Worker
	db             *sql.DB
	clusterManager *Manager
	proxyClient    *ProxyClient
	log            *logrus.Entry
}

// NewSTSSessionSyncManager creates a new STS session sync manager.
func NewSTSSessionSyncManager(db *sql.DB, clusterManager *Manager) *STSSessionSyncManager {
	return &STSSessionSyncManager{
		db:             db,
		clusterManager: clusterManager,
		proxyClient:    NewDynamicProxyClient(clusterManager.GetTLSConfig),
		log:            logrus.WithField("component", "sts-session-sync"),
	}
}

// Start begins the periodic synchronization loop. It reuses the access-key
// sync interval and enable flag: temporary credentials are access keys with a
// shorter life, and splitting the knobs would only invite them to drift apart.
func (m *STSSessionSyncManager) Start(ctx context.Context) {

	// The loop always runs: each round looks at whether the cluster has
	// this sync on, a node that just joined before its settings arrive too.
	interval := SyncInterval(ctx, m.db, "access_key_sync_interval_seconds", m.log)
	m.log.WithField("interval_seconds", int(interval/time.Second)).Info("Starting STS session synchronization manager")
	m.Spawn(func() { m.syncLoop(ctx, interval) })
}

// TriggerSync pushes the current state to all peers immediately. Called right
// after issuing or revoking a session so a client using the credential through
// a load balancer doesn't have to wait for the next tick.
func (m *STSSessionSyncManager) TriggerSync(ctx context.Context) {
	runDetached(&m.Worker, ctx, m.syncAllSessions)
}

func (m *STSSessionSyncManager) syncLoop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	syncIfEnabled(ctx, m.db, "auto_access_key_sync_enabled", m.syncAllSessions)

	for {
		select {
		case <-ctx.Done():
			m.log.Info("STS session sync loop stopped")
			return
		case <-m.Stopped():
			m.log.Info("STS session sync loop stopped")
			return
		case <-ticker.C:
			syncIfEnabled(ctx, m.db, "auto_access_key_sync_enabled", m.syncAllSessions)
		}
	}
}

// syncAllSessions sends one batch to every healthy peer.
func (m *STSSessionSyncManager) syncAllSessions(ctx context.Context) {
	localNodeID, targetNodes := m.targets(ctx)
	if len(targetNodes) == 0 {
		return
	}
	m.pruneStaleTombstones(ctx)
	payload := m.payload(ctx)
	if payload == nil {
		return
	}
	nodeToken, err := m.clusterManager.GetLocalNodeToken(ctx)
	if err != nil {
		m.log.WithError(err).Error("Failed to get node token for STS session sync")
		return
	}
	for _, node := range targetNodes {
		if err := m.sendToNode(ctx, payload, node, localNodeID, nodeToken); err != nil {
			m.log.WithFields(logrus.Fields{
				"node_id": node.ID,
				"error":   err,
			}).Warn("Failed to sync STS sessions to node")
		}
	}
}

// targets gives this node's ID and the healthy peers it sends to; none when it
// is in no cluster.
func (m *STSSessionSyncManager) targets(ctx context.Context) (string, []*Node) {
	if !m.clusterManager.IsClusterEnabled() {
		return "", nil
	}
	localNodeID, err := m.clusterManager.GetLocalNodeID(ctx)
	if err != nil {
		m.log.WithError(err).Error("Failed to get local node ID")
		return "", nil
	}
	nodes, err := m.clusterManager.healthyPeers(ctx, localNodeID)
	if err != nil {
		m.log.WithError(err).Error("Failed to get healthy nodes")
		return "", nil
	}
	return localNodeID, nodes
}

// payload is the batch sent to the peers: the sessions in force here and the
// deletions recorded here; nil when there is neither or they cannot be read.
func (m *STSSessionSyncManager) payload(ctx context.Context) *STSSessionSyncPayload {
	sessions, err := m.listLocalSessions(ctx)
	if err != nil {
		m.log.WithError(err).Error("Failed to list local STS sessions")
		return nil
	}
	deletions, err := ListDeletions(ctx, m.db, EntityTypeSTSSession)
	if err != nil {
		m.log.WithError(err).Error("Failed to list STS session tombstones")
		return nil
	}
	if len(sessions) == 0 && len(deletions) == 0 {
		return nil
	}
	p := &STSSessionSyncPayload{Sessions: sessions, Deletions: make([]string, 0, len(deletions)), DeletedAt: make(map[string]int64, len(deletions))}
	for _, d := range deletions {
		p.Deletions = append(p.Deletions, d.EntityID)
		p.DeletedAt[d.EntityID] = d.DeletedAt
	}
	return p
}

func (m *STSSessionSyncManager) listLocalSessions(ctx context.Context) ([]*STSSessionData, error) {
	rows, err := m.db.QueryContext(ctx, `
		SELECT temp_access_key_id, secret_access_key, session_token, user_id, COALESCE(session_policy, ''),
		       COALESCE(role_arn, ''), COALESCE(role_session_name, ''), policy_mode, created_at, expires_at
		FROM sts_sessions
		WHERE expires_at > ?
	`, time.Now().Unix())
	if err != nil {
		return nil, fmt.Errorf("failed to query sts sessions: %w", err)
	}
	defer rows.Close()

	var sessions []*STSSessionData
	for rows.Next() {
		var s STSSessionData
		if err := rows.Scan(&s.TempAccessKeyID, &s.SecretAccessKey, &s.SessionToken,
			&s.UserID, &s.SessionPolicy, &s.RoleARN, &s.RoleSessionName, &s.PolicyMode,
			&s.CreatedAt, &s.ExpiresAt); err != nil {
			return nil, err
		}
		sessions = append(sessions, &s)
	}
	return sessions, rows.Err()
}

// pruneStaleTombstones drops tombstones older than the longest possible session
// lifetime: past that point the session would have expired on every node on its
// own, so the tombstone can no longer change any outcome.
func (m *STSSessionSyncManager) pruneStaleTombstones(ctx context.Context) {
	cutoff := time.Now().Unix() - stsTombstoneRetentionSeconds
	if _, err := m.db.ExecContext(ctx, `
		DELETE FROM cluster_deletion_log
		WHERE entity_type = ? AND deleted_at < ?
	`, EntityTypeSTSSession, cutoff); err != nil {
		m.log.WithError(err).Warn("Failed to prune STS session tombstones")
	}
}

// stsTombstoneRetentionSeconds is the maximum session lifetime (12 h) plus a
// day of margin for clock skew and nodes that stay down for a while.
const stsTombstoneRetentionSeconds = 43200 + 86400

func (m *STSSessionSyncManager) sendToNode(ctx context.Context, payload *STSSessionSyncPayload, node *Node, sourceNodeID, nodeToken string) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal sts session payload: %w", err)
	}

	url := fmt.Sprintf("%s/api/internal/cluster/sts-session-sync", node.Endpoint)
	req, err := m.proxyClient.CreateAuthenticatedRequest(ctx, "POST", url, bytes.NewReader(body), sourceNodeID, nodeToken)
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

// SyncToNode pushes the current state to a single node, used to bootstrap a
// newly-joined node without waiting for the periodic ticker.
func (m *STSSessionSyncManager) SyncToNode(ctx context.Context, node *Node) {
	if !m.clusterManager.IsClusterEnabled() {
		return
	}

	localNodeID, err := m.clusterManager.GetLocalNodeID(ctx)
	if err != nil {
		m.log.WithError(err).Error("SyncToNode(sts): failed to get local node ID")
		return
	}
	nodeToken, err := m.clusterManager.GetLocalNodeToken(ctx)
	if err != nil {
		m.log.WithError(err).Error("SyncToNode(sts): failed to get node token")
		return
	}

	sessions, err := m.listLocalSessions(ctx)
	if err != nil {
		m.log.WithError(err).Error("SyncToNode(sts): failed to list local sessions")
		return
	}
	if len(sessions) == 0 {
		return
	}

	if err := m.sendToNode(ctx, &STSSessionSyncPayload{Sessions: sessions}, node, localNodeID, nodeToken); err != nil {
		m.log.WithFields(logrus.Fields{"node_id": node.ID, "error": err}).
			Warn("SyncToNode(sts): failed to push sessions")
	}
}
