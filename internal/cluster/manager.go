package cluster

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/maxiofs/maxiofs/internal/bgwork"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/maxiofs/maxiofs/internal/kek"
	"github.com/maxiofs/maxiofs/internal/storageclass"
	"github.com/sirupsen/logrus"
)

// ErrClusterDegraded is returned when a write cannot satisfy the configured
var ErrClusterDegraded = errors.New("cluster degraded — write quorum unavailable")

// Manager handles cluster operations
type Manager struct {
	db                  *sql.DB
	healthCheckInterval time.Duration
	bgwork.Worker
	log               *logrus.Entry
	tlsConfig         atomic.Pointer[tls.Config]
	clusterHTTPClient atomic.Pointer[http.Client]

	healthClientMu   sync.Mutex
	healthHTTPClient *http.Client
	healthClientTLS  *tls.Config

	currentCert       atomic.Pointer[tls.Certificate]
	storagePressureFn StoragePressureEmitter
	replicaCaughtUp   atomic.Pointer[func(nodeID string, since time.Time)]
	nodeRemoved       atomic.Pointer[func(nodeID string)]
	healthChanged     atomic.Pointer[func()]
	left              atomic.Pointer[func(localID string)]
	// drainsDone holds the drained nodes whose last health check said they
	// hold no data any more, and drainProgress how far the others said they
	// are in moving their objects.
	drainsDone    sync.Map
	drainProgress sync.Map
	// rooms is the room of each node, held and free, as the last balance
	// count found it.
	rooms sync.Map
	// placementChanged is when this node last changed the copies of a write,
	// or was told of a change (unix nanoseconds).
	placementChanged atomic.Int64
	// taskObserver is told of each anti-entropy cycle, dead-node check and
	// initial sync.
	taskObserver atomic.Pointer[bgwork.TaskObserver]
	// drainRead is LocalDrainDone as OutOfService last read it; a reading of an
	// older drainGeneration is not used.
	drainRead       atomic.Pointer[drainReading]
	drainGeneration atomic.Uint64
}

// SetTaskObserver sets what is told of each run of the cluster's background
// tasks.
func (m *Manager) SetTaskObserver(observe bgwork.TaskObserver) {
	m.taskObserver.Store(&observe)
}

// observeTask runs fn as one run of task, told to the task observer.
func (m *Manager) observeTask(task string, fn func() error) error {
	var observe bgwork.TaskObserver
	if o := m.taskObserver.Load(); o != nil {
		observe = *o
	}
	return observe.Observe(task, fn)
}

// OnNodeRemoved sets what runs when a member of the cluster is removed here.
func (m *Manager) OnNodeRemoved(fn func(nodeID string)) {
	m.nodeRemoved.Store(&fn)
}

// OnHealthChange sets what runs when the health of a node changes here. It
// must not block: it runs inside health checks and requests.
func (m *Manager) OnHealthChange(fn func()) {
	m.healthChanged.Store(&fn)
}

func (m *Manager) noteHealthChange() {
	if fn := m.healthChanged.Load(); fn != nil {
		(*fn)()
	}
}

// OnLeft sets what runs once this node has left the cluster, given the ID it
// had in it.
func (m *Manager) OnLeft(fn func(localID string)) {
	m.left.Store(&fn)
}

// OnReplicaBack sets what runs when a node that missed writes is healthy
// again: since is the modification time of the earliest write it missed.
func (m *Manager) OnReplicaBack(fn func(nodeID string, since time.Time)) {
	m.replicaCaughtUp.Store(&fn)
}

// StoragePressureEvent is emitted when a node crosses the storage-pressure
// threshold in either direction.
type StoragePressureEvent struct {
	NodeID           string
	NodeName         string
	Kind             string  // "node_storage_pressure" | "node_storage_pressure_resolved"
	UsagePercent     float64 // current disk usage at the time of the transition
	ThresholdPercent float64
}

// StoragePressureEmitter is invoked on healthy↔storage_pressure transitions.
// Implementations must not block (they run inside the health-check loop).
type StoragePressureEmitter func(ev StoragePressureEvent)

// SetStoragePressureEmitter installs (or clears) the emitter callback.
// Called from server.New after the server struct is built so the SSE bridge
// can be wired without an import cycle.
func (m *Manager) SetStoragePressureEmitter(fn StoragePressureEmitter) {
	m.storagePressureFn = fn
}

// ErrNodeNotFound: no node of the cluster has the ID.
var ErrNodeNotFound = errors.New("node not found")

// NewManager creates a new cluster manager.
func NewManager(db *sql.DB) *Manager {
	m := &Manager{
		db:                  db,
		healthCheckInterval: 30 * time.Second,
		log:                 logrus.WithField("component", "cluster-manager"),
	}
	m.clusterHTTPClient.Store(&http.Client{Timeout: 10 * time.Second})

	// Try to load TLS config from DB (if cluster already initialized with certs)
	if err := m.loadTLSConfig(); err != nil {
		m.log.WithError(err).Debug("No TLS config loaded (cluster may not be initialized yet)")
	}

	m.repairEmptyNodeTokens()
	m.repairS3URL()

	return m
}

// repairS3URL keeps this node's row saying that it takes the S3 requests other
// nodes send it on its cluster port. Earlier releases had its S3 API there, or
// the cluster's public URL, often a load balancer's. The other nodes take the
// row as they take any change to it.
func (m *Manager) repairS3URL() {
	if _, err := m.db.Exec(`UPDATE cluster_nodes SET api_url = endpoint, changed_at = MAX(?, changed_at + 1)
		WHERE id = (SELECT node_id FROM cluster_config LIMIT 1) AND api_url != endpoint`, time.Now().Unix()); err != nil {
		m.log.WithError(err).Warn("Failed to store where this node takes S3 requests")
	}
}

// repairEmptyNodeTokens fills node_token for any cluster_nodes row where it is empty,
// using the cluster_token from cluster_config. This heals deployments that were joined
// before the JoinPackageNode fix was in place.
func (m *Manager) repairEmptyNodeTokens() {
	var clusterToken string
	if err := m.db.QueryRow("SELECT cluster_token FROM cluster_config LIMIT 1").Scan(&clusterToken); err != nil || clusterToken == "" {
		return // cluster not initialized yet — nothing to repair
	}

	result, err := m.db.Exec(
		"UPDATE cluster_nodes SET node_token = ? WHERE node_token = '' OR node_token IS NULL",
		clusterToken,
	)
	if err != nil {
		m.log.WithError(err).Warn("Failed to repair empty node tokens")
		return
	}
	if n, _ := result.RowsAffected(); n > 0 {
		m.log.WithField("rows_fixed", n).Info("Repaired cluster nodes with missing node_token")
	}
}

// InitializeCluster initializes a new cluster with this node.
// nodeEndpoint is the cluster inter-node address (scheme://ip:clusterPort) other nodes will use to reach this node.
func (m *Manager) InitializeCluster(ctx context.Context, nodeName, region, nodeEndpoint string) (string, error) {
	if nodeEndpoint == "" {
		return "", fmt.Errorf("node cluster endpoint is required")
	}
	// Check if cluster is already initialized
	var exists int
	err := m.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM cluster_config").Scan(&exists)
	if err != nil && err != sql.ErrNoRows {
		return "", fmt.Errorf("failed to check cluster config: %w", err)
	}

	if exists > 0 {
		return "", fmt.Errorf("cluster already initialized")
	}

	// Generate node ID and cluster token
	nodeID := uuid.New().String()
	clusterToken, err := generateClusterToken()
	if err != nil {
		return "", fmt.Errorf("failed to generate cluster token: %w", err)
	}

	// Generate internal CA and node certificate for inter-node TLS
	caCertPEM, caKeyPEM, err := GenerateCA()
	if err != nil {
		return "", fmt.Errorf("failed to generate internal CA: %w", err)
	}

	nodeCertPEM, nodeKeyPEM, err := GenerateNodeCert(caCertPEM, caKeyPEM, nodeName, nodeEndpoint)
	if err != nil {
		return "", fmt.Errorf("failed to generate node certificate: %w", err)
	}

	// Insert cluster config with TLS certs
	_, err = m.db.ExecContext(ctx, `
		INSERT INTO cluster_config (node_id, node_name, cluster_token, is_cluster_enabled, region, ca_cert, ca_key, node_cert, node_key)
		VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?)
	`, nodeID, nodeName, clusterToken, region, string(caCertPEM), string(caKeyPEM), string(nodeCertPEM), string(nodeKeyPEM))
	if err != nil {
		return "", fmt.Errorf("failed to initialize cluster: %w", err)
	}

	// Add this node to cluster_nodes table
	_, err = m.db.ExecContext(ctx, `
		INSERT INTO cluster_nodes (
			id, name, endpoint, api_url, node_token, region, priority,
			health_status, latency_ms, capacity_total, capacity_used, bucket_count, changed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, nodeID, nodeName, nodeEndpoint, nodeEndpoint, clusterToken, region, 100,
		HealthStatusHealthy, 0, 0, 0, 0, time.Now().Unix())
	if err != nil {
		return "", fmt.Errorf("failed to add node to cluster: %w", err)
	}

	m.log.WithFields(logrus.Fields{
		"node_id":   nodeID,
		"node_name": nodeName,
		"region":    region,
	}).Info("Cluster initialized")

	// Load TLS config into memory
	if err := m.loadTLSConfig(); err != nil {
		m.log.WithError(err).Warn("Failed to load TLS config after initialization")
	} else {
		m.log.Info("Inter-node TLS enabled with auto-generated certificates")
	}

	return clusterToken, nil
}

// JoinPackageNode is the wire format for a Node inside a ClusterJoinPackage.
type JoinPackageNode struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Endpoint  string `json:"endpoint"`
	APIURL    string `json:"api_url,omitempty"`
	NodeToken string `json:"node_token"`
	Region    string `json:"region"`
	Priority  int    `json:"priority"`
	ChangedAt int64  `json:"changed_at,omitempty"`
	Drained   bool   `json:"drained,omitempty"`
	// StorageClass is empty for STANDARD.
	StorageClass string `json:"storage_class,omitempty"`
}

// NodesToJoinPackage converts a slice of *Node into []*JoinPackageNode, preserving
// the NodeToken that json:"-" would otherwise strip during serialization.
func NodesToJoinPackage(nodes []*Node) []*JoinPackageNode {
	out := make([]*JoinPackageNode, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, &JoinPackageNode{
			ID:        n.ID,
			Name:      n.Name,
			Endpoint:  n.Endpoint,
			APIURL:    n.APIURL,
			NodeToken: n.NodeToken,
			Region:    n.Region,
			Priority:  n.Priority,
			ChangedAt: n.ChangedAt,
			Drained:   n.Drained,

			StorageClass: n.StorageClass,
		})
	}
	return out
}

// ClusterJoinPackage is the complete join payload that Node A pushes to Node B via port 8081.
// Node B uses the CA key to generate its OWN cert+key (with its own IP in the SANs),
// so every node has a cert valid for its own address, all signed by the same CA.
type ClusterJoinPackage struct {
	NodeID         string             `json:"node_id"`
	NodeName       string             `json:"node_name"`
	ClusterToken   string             `json:"cluster_token"`
	Region         string             `json:"region"`
	CACertPEM      string             `json:"ca_cert"`
	CAKeyPEM       string             `json:"ca_key"` // sent once so Node B can sign its own cert
	JWTSecret      string             `json:"jwt_secret"`
	SelfEndpoint   string             `json:"self_endpoint"` // Node B's 8082 URL — used for cert SANs
	APIURL         string             `json:"api_url"`       // Node B's S3 API public URL
	Nodes          []*JoinPackageNode `json:"nodes"`
	EncryptionKeys []kek.KeyRecord    `json:"encryption_keys,omitempty"`
	// EncryptionSecret is the secret stored credentials are encrypted with.
	EncryptionSecret string `json:"encryption_secret,omitempty"`
}

// joinEmptied are the tables a node empties when it joins a cluster: the
// cluster sends it all of them. A table comes before those it references.
var joinEmptied = []string{
	"access_keys", "console_sessions", "sts_sessions", "user_capability_overrides",
	"bucket_permissions", "group_members", "groups", "idp_group_mappings", "identity_providers",
	"users", "tenants",
	"iam_policy_versions", "iam_policies", "iam_policy_attachments", "iam_inline_policies", "iam_roles",
	"shares", "replication_rules", "bucket_inventory_configs",
	"system_settings", "logging_targets", "cluster_global_config",
	"cluster_deletion_log", "cluster_deletion_log_delivery", "ha_pending_metadata_ops",
	"ha_bucket_tombstones", "ha_row_versions",
	"cluster_user_sync", "cluster_tenant_sync", "cluster_access_key_sync", "cluster_group_sync",
	"cluster_group_mapping_sync", "cluster_idp_provider_sync", "cluster_bucket_permission_sync",
	"cluster_nodes", "cluster_config",
}

// emptyForJoin empties, all or nothing, every table of joinEmptied.
func (m *Manager) emptyForJoin(ctx context.Context) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	for _, table := range joinEmptied {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil { //nolint:gosec // G202: a table of joinEmptied
			return fmt.Errorf("empty %s: %w", table, err)
		}
	}
	return tx.Commit()
}

func checkJoinFields(pkg *ClusterJoinPackage) error {
	if pkg.ClusterToken == "" || pkg.CACertPEM == "" || pkg.CAKeyPEM == "" || pkg.SelfEndpoint == "" {
		return fmt.Errorf("incomplete join package: missing required fields")
	}
	return nil
}

// CheckJoinPackage checks a join package before this node acts on it: its
// fields, and a certificate the cluster's CA signs for this node that TLS
// takes. Nothing is written.
func (m *Manager) CheckJoinPackage(pkg *ClusterJoinPackage) error {
	if err := checkJoinFields(pkg); err != nil {
		return err
	}
	nodeCertPEM, nodeKeyPEM, err := GenerateNodeCert([]byte(pkg.CACertPEM), []byte(pkg.CAKeyPEM), pkg.NodeName, pkg.SelfEndpoint)
	if err != nil {
		return fmt.Errorf("failed to generate node certificate: %w", err)
	}
	var probe atomic.Pointer[tls.Certificate]
	if _, err := BuildClusterTLSConfig([]byte(pkg.CACertPEM), nodeCertPEM, nodeKeyPEM, &probe); err != nil {
		return fmt.Errorf("the cluster's certificates make no TLS configuration: %w", err)
	}
	return nil
}

// UndoJoin removes what accepting a join wrote: this node stands alone
// again, and can be joined to a cluster anew.
func (m *Manager) UndoJoin(ctx context.Context) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	for _, table := range []string{"cluster_config", "cluster_nodes"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil { //nolint:gosec // G202: a table named here
			return fmt.Errorf("undo join: empty %s: %w", table, err)
		}
	}
	return tx.Commit()
}

// AcceptClusterJoin applies a ClusterJoinPackage sent by Node A.
// Generates this node's own TLS cert+key using the cluster CA (with SelfEndpoint IP in the SANs),
// stores config in DB, and loads TLS into memory.
func (m *Manager) AcceptClusterJoin(ctx context.Context, pkg *ClusterJoinPackage) error {
	if err := checkJoinFields(pkg); err != nil {
		return err
	}

	// Generate this node's own cert+key. SelfEndpoint carries the node's real IP so
	// the cert SANs are correct for TLS verification by any peer in the cluster.
	nodeCertPEM, nodeKeyPEM, err := GenerateNodeCert([]byte(pkg.CACertPEM), []byte(pkg.CAKeyPEM), pkg.NodeName, pkg.SelfEndpoint)
	if err != nil {
		return fmt.Errorf("failed to generate node certificate: %w", err)
	}

	// The node takes everything from the cluster: nothing it held stays.
	if err := m.emptyForJoin(ctx); err != nil {
		return fmt.Errorf("failed to empty this node before it joins: %w", err)
	}

	// Every node holds the CA key: it renews its own certificate with it, and
	// adds nodes when it coordinates.
	_, err = m.db.ExecContext(ctx, `
		INSERT INTO cluster_config (node_id, node_name, cluster_token, is_cluster_enabled, region, ca_cert, ca_key, node_cert, node_key)
		VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?)
	`, pkg.NodeID, pkg.NodeName, pkg.ClusterToken, pkg.Region, pkg.CACertPEM, pkg.CAKeyPEM, string(nodeCertPEM), string(nodeKeyPEM))
	if err != nil {
		return fmt.Errorf("failed to store cluster config: %w", err)
	}

	// Add all existing cluster nodes (convert JoinPackageNode → Node to preserve NodeToken)
	for _, jn := range pkg.Nodes {
		if jn == nil || jn.ID == pkg.NodeID {
			continue
		}
		node := &Node{
			ID:        jn.ID,
			Name:      jn.Name,
			Endpoint:  jn.Endpoint,
			APIURL:    jn.APIURL,
			NodeToken: jn.NodeToken,
			Region:    jn.Region,
			Priority:  jn.Priority,
			ChangedAt: jn.ChangedAt,
			Drained:   jn.Drained,

			StorageClass: jn.StorageClass,
		}
		if err := m.AddNode(ctx, node); err != nil {
			m.log.WithError(err).WithField("node_id", jn.ID).Warn("Failed to add node during join")
		}
	}

	// Add this node itself to cluster_nodes so it appears in ListNodes()
	_, err = m.db.ExecContext(ctx, `
		INSERT OR REPLACE INTO cluster_nodes (
			id, name, endpoint, api_url, node_token, region, priority,
			health_status, latency_ms, capacity_total, capacity_used, bucket_count, changed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, pkg.NodeID, pkg.NodeName, pkg.SelfEndpoint, pkg.APIURL, pkg.ClusterToken, pkg.Region, 5,
		HealthStatusHealthy, 0, 0, 0, 0, time.Now().Unix())
	if err != nil {
		m.log.WithError(err).Warn("Failed to add self to cluster_nodes during join")
	}

	if err := m.loadTLSConfig(); err != nil {
		return fmt.Errorf("failed to load TLS config after join: %w", err)
	}

	m.log.WithField("node_id", pkg.NodeID).Info("Cluster join package applied, TLS ready")
	return nil
}

// LeaveCluster removes this node from the cluster
func (m *Manager) LeaveCluster(ctx context.Context) error {
	localID, _ := m.GetLocalNodeID(ctx)
	_, err := m.db.ExecContext(ctx, `
		UPDATE cluster_config SET is_cluster_enabled = 0
	`)
	if err != nil {
		return fmt.Errorf("failed to leave cluster: %w", err)
	}

	m.log.Info("Left cluster")
	if fn := m.left.Load(); fn != nil && localID != "" {
		(*fn)(localID)
	}
	return nil
}

// writesPlaced reports whether this node gave its writes their location.
func (m *Manager) writesPlaced(ctx context.Context) (bool, error) {
	var placed int
	if err := m.db.QueryRowContext(ctx, `SELECT writes_placed FROM cluster_config LIMIT 1`).Scan(&placed); err != nil {
		return false, err
	}
	return placed == 1, nil
}

// setWritesPlaced records that this node gave its writes their location.
func (m *Manager) setWritesPlaced(ctx context.Context) error {
	_, err := m.db.ExecContext(ctx, `UPDATE cluster_config SET writes_placed = 1`)
	return err
}

// IsClusterEnabled checks if cluster mode is enabled
func (m *Manager) IsClusterEnabled() bool {
	var enabled int
	err := m.db.QueryRow("SELECT is_cluster_enabled FROM cluster_config LIMIT 1").Scan(&enabled)
	if err != nil {
		return false
	}
	return enabled == 1
}

// GetConfig returns this node's cluster configuration
func (m *Manager) GetConfig(ctx context.Context) (*ClusterConfig, error) {
	var config ClusterConfig
	var isEnabled int

	err := m.db.QueryRowContext(ctx, `
		SELECT node_id, node_name, cluster_token, is_cluster_enabled, region, created_at
		FROM cluster_config
		LIMIT 1
	`).Scan(&config.NodeID, &config.NodeName, &config.ClusterToken, &isEnabled, &config.Region, &config.CreatedAt)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("cluster not initialized")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get cluster config: %w", err)
	}

	config.IsClusterEnabled = isEnabled == 1
	return &config, nil
}

// AddNode adds a new node to the cluster (or updates key fields if it already exists).
// Uses INSERT ... ON CONFLICT to preserve health_status, latency, capacity, etc.
func (m *Manager) AddNode(ctx context.Context, node *Node) error {
	if err := m.insertNode(ctx, m.db, node); err != nil {
		return err
	}
	m.log.WithFields(logrus.Fields{
		"node_id":   node.ID,
		"node_name": node.Name,
		"endpoint":  node.Endpoint,
	}).Info("Node added to cluster")
	return nil
}

// CheckAddNode checks this node can record a node, without recording it.
func (m *Manager) CheckAddNode(ctx context.Context, node *Node) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to add node: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // nothing is kept
	probe := *node
	return m.insertNode(ctx, tx, &probe)
}

func (m *Manager) insertNode(ctx context.Context, q interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, node *Node) error {
	if node.ID == "" {
		node.ID = uuid.New().String()
	}
	now := time.Now()
	if node.ChangedAt == 0 {
		node.ChangedAt = now.Unix()
	}
	_, err := q.ExecContext(ctx, `
		INSERT INTO cluster_nodes (
			id, name, endpoint, api_url, node_token, region, priority,
			health_status, latency_ms, capacity_total, capacity_used,
			bucket_count, metadata, created_at, updated_at, changed_at, drained, storage_class
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name       = excluded.name,
			endpoint   = excluded.endpoint,
			api_url    = CASE WHEN excluded.api_url != '' THEN excluded.api_url ELSE cluster_nodes.api_url END,
			node_token = CASE WHEN excluded.node_token != '' THEN excluded.node_token ELSE cluster_nodes.node_token END,
			region     = excluded.region,
			priority   = excluded.priority,
			updated_at = excluded.updated_at,
			changed_at = excluded.changed_at,
			drained    = excluded.drained,
			storage_class = excluded.storage_class
	`, node.ID, node.Name, node.Endpoint, node.APIURL, node.NodeToken, node.Region, node.Priority,
		HealthStatusUnknown, 0, 0, 0, 0, node.Metadata, now, now, node.ChangedAt, node.Drained, node.StorageClass)
	if err != nil {
		return fmt.Errorf("failed to add node: %w", err)
	}
	return nil
}

// GetNode retrieves a node by ID
// nodeColumnNames are the cluster_nodes columns scanNode reads, in its order.
var nodeColumnNames = []string{
	"id", "name", "endpoint", "api_url", "node_token", "region", "priority",
	"health_status", "last_health_check", "last_seen", "latency_ms",
	"capacity_total", "capacity_used", "bucket_count", "metadata",
	"created_at", "updated_at", "unavailable_since",
	"changed_at", "drained", "storage_class",
}

// nodeColumns lists nodeColumnNames for a SELECT, each prefixed with alias.
func nodeColumns(alias string) string {
	cols := make([]string, len(nodeColumnNames))
	for i, c := range nodeColumnNames {
		cols[i] = alias + c
	}
	return strings.Join(cols, ", ")
}

type rowScanner interface {
	Scan(dest ...any) error
}

// scanNode reads one row selected with nodeColumns.
func scanNode(row rowScanner) (*Node, error) {
	var node Node
	var lastHealthCheck, lastSeen, unavailableSince sql.NullTime
	if err := row.Scan(
		&node.ID, &node.Name, &node.Endpoint, &node.APIURL, &node.NodeToken, &node.Region, &node.Priority,
		&node.HealthStatus, &lastHealthCheck, &lastSeen, &node.LatencyMs,
		&node.CapacityTotal, &node.CapacityUsed, &node.BucketCount, &node.Metadata,
		&node.CreatedAt, &node.UpdatedAt, &unavailableSince,
		&node.ChangedAt, &node.Drained, &node.StorageClass,
	); err != nil {
		return nil, err
	}
	if lastHealthCheck.Valid {
		node.LastHealthCheck = &lastHealthCheck.Time
	}
	if lastSeen.Valid {
		node.LastSeen = &lastSeen.Time
	}
	if unavailableSince.Valid {
		node.UnavailableSince = &unavailableSince.Time
	}
	return &node, nil
}

// queryNodes runs a query selecting nodeColumns and reads every row.
func (m *Manager) queryNodes(ctx context.Context, query string, args ...any) ([]*Node, error) {
	rows, err := m.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var nodes []*Node
	for rows.Next() {
		node, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	return nodes, rows.Err()
}

// ProxyClient returns the client used for authenticated inter-node calls, so
// callers forward over the same channel rather than building their own.
func (m *Manager) ProxyClient() *ProxyClient {
	return NewDynamicProxyClient(m.GetTLSConfig)
}

func (m *Manager) GetNode(ctx context.Context, nodeID string) (*Node, error) {
	node, err := scanNode(m.db.QueryRowContext(ctx, `SELECT `+nodeColumns("")+` FROM cluster_nodes WHERE id = ?`, nodeID))
	if err == sql.ErrNoRows {
		return nil, ErrNodeNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get node: %w", err)
	}
	return node, nil
}

// ListNodes returns all nodes in the cluster
func (m *Manager) ListNodes(ctx context.Context) ([]*Node, error) {
	nodes, err := m.queryNodes(ctx, `SELECT `+nodeColumns("")+` FROM cluster_nodes ORDER BY priority ASC, name ASC`)
	if err != nil {
		return nil, fmt.Errorf("failed to list nodes: %w", err)
	}
	return nodes, nil
}

// UpdateNode updates node information
func (m *Manager) UpdateNode(ctx context.Context, node *Node) error {
	now := time.Now()
	_, err := m.db.ExecContext(ctx, `
		UPDATE cluster_nodes
		SET name = ?, region = ?, priority = ?, metadata = ?, updated_at = ?,
		    changed_at = MAX(?, changed_at + 1)
		WHERE id = ?
	`, node.Name, node.Region, node.Priority, node.Metadata, now, now.Unix(), node.ID)

	if err != nil {
		return fmt.Errorf("failed to update node: %w", err)
	}

	m.log.WithFields(logrus.Fields{
		"node_id": node.ID,
	}).Info("Node updated")

	return nil
}

// RemoveNode removes a node from the cluster. The removal is recorded and
// sent with the membership, so every node removes it and none adds it back.
func (m *Manager) RemoveNode(ctx context.Context, nodeID string) error {
	var changed int64
	if err := m.db.QueryRowContext(ctx, `SELECT changed_at FROM cluster_nodes WHERE id = ?`, nodeID).Scan(&changed); err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("failed to remove node: %w", err)
	}
	localID, _ := m.GetLocalNodeID(ctx)
	if err := m.RemoveNodeAt(ctx, nodeID, DeletedAfter(changed), localID); err != nil {
		return fmt.Errorf("failed to remove node: %w", err)
	}

	m.log.WithFields(logrus.Fields{
		"node_id": nodeID,
	}).Info("Node removed from cluster")

	return nil
}

// GetHealthyNodes returns the nodes in service: healthy, slow, or under
// storage pressure (see Node.InService). Those under pressure take no new data.
func (m *Manager) GetHealthyNodes(ctx context.Context) ([]*Node, error) {
	nodes, err := m.queryNodes(ctx, `SELECT `+nodeColumns("")+` FROM cluster_nodes
		WHERE health_status IN (?, ?, ?) ORDER BY priority ASC, name ASC`,
		HealthStatusHealthy, HealthStatusDegraded, HealthStatusStoragePressure)
	if err != nil {
		return nil, fmt.Errorf("failed to list healthy nodes: %w", err)
	}
	return nodes, nil
}

// markNodeUnavailable marks a node unavailable after a request to it failed,
// and keeps when it first was: the dead-node threshold counts from then.
func (m *Manager) markNodeUnavailable(ctx context.Context, nodeID, reason string) {
	now := time.Now()
	res, err := m.db.ExecContext(ctx,
		`UPDATE cluster_nodes
		 SET health_status = ?, updated_at = ?,
		     unavailable_since = COALESCE(unavailable_since, ?)
		 WHERE id = ? AND health_status != ?`,
		HealthStatusUnavailable, now, now, nodeID, HealthStatusDead,
	)
	if err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{
			"node_id": nodeID, "reason": reason,
		}).Warn("failed to mark node unavailable")
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		m.noteHealthChange()
	}
}

// healthyPeers gives the nodes in service but localID; every node holds every
// entry.
func (m *Manager) healthyPeers(ctx context.Context, localID string) ([]*Node, error) {
	healthy, err := m.GetHealthyNodes(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(healthy, func(n *Node) bool { return n.ID == localID }), nil
}

// GetClusterStatus returns overall cluster status
func (m *Manager) GetClusterStatus(ctx context.Context) (*ClusterStatus, error) {
	status := &ClusterStatus{
		IsEnabled:   m.IsClusterEnabled(),
		LastUpdated: time.Now(),
	}

	// Count nodes by health status
	err := m.db.QueryRowContext(ctx, `
		SELECT
			COUNT(*) as total,
			COALESCE(SUM(CASE WHEN health_status = ? THEN 1 ELSE 0 END), 0) as healthy,
			COALESCE(SUM(CASE WHEN health_status = ? THEN 1 ELSE 0 END), 0) as degraded,
			COALESCE(SUM(CASE WHEN health_status = ? THEN 1 ELSE 0 END), 0) as unavailable
		FROM cluster_nodes
	`, HealthStatusHealthy, HealthStatusDegraded, HealthStatusUnavailable).Scan(
		&status.TotalNodes,
		&status.HealthyNodes,
		&status.DegradedNodes,
		&status.UnavailableNodes,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get cluster status: %w", err)
	}

	status.TotalBuckets = 0

	return status, nil
}

// generateClusterToken generates a secure random cluster token
func generateClusterToken() (string, error) {
	b := make([]byte, 32) // 256 bits
	_, err := rand.Read(b)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// GetNodeToken retrieves the node_token for a given node ID
// This is used for HMAC authentication in cluster replication
func (m *Manager) GetNodeToken(ctx context.Context, nodeID string) (string, error) {
	var nodeToken string
	err := m.db.QueryRowContext(ctx, `
		SELECT node_token FROM cluster_nodes WHERE id = ? AND health_status != 'removed'
	`, nodeID).Scan(&nodeToken)

	if err == sql.ErrNoRows {
		return "", fmt.Errorf("node not found: %s", nodeID)
	}
	if err != nil {
		return "", fmt.Errorf("failed to get node token: %w", err)
	}

	return nodeToken, nil
}

// GetLocalNodeID returns the ID of the local node
func (m *Manager) GetLocalNodeID(ctx context.Context) (string, error) {
	config, err := m.GetConfig(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get cluster config: %w", err)
	}
	return config.NodeID, nil
}

// GetLocalNodeName returns the node_name of the local node
func (m *Manager) GetLocalNodeName(ctx context.Context) (string, error) {
	config, err := m.GetConfig(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get cluster config: %w", err)
	}
	return config.NodeName, nil
}

// GetLocalNodeToken returns the node_token of the local node
// This is used for signing outgoing cluster replication requests
func (m *Manager) GetLocalNodeToken(ctx context.Context) (string, error) {
	nodeID, err := m.GetLocalNodeID(ctx)
	if err != nil {
		return "", err
	}
	return m.GetNodeToken(ctx, nodeID)
}

// GetTLSConfig returns the cluster TLS config for outbound client connections,
// or nil if TLS is not configured.
func (m *Manager) GetTLSConfig() *tls.Config {
	return m.tlsConfig.Load()
}

// GetServerTLSConfig returns a TLS config for the cluster server listener.
func (m *Manager) GetServerTLSConfig() (*tls.Config, error) {
	return BuildServerTLSConfig(&m.currentCert)
}

// GetCACertPEM returns the PEM-encoded CA certificate from the database.
func (m *Manager) GetCACertPEM() string {
	var caCert string
	err := m.db.QueryRow("SELECT ca_cert FROM cluster_config LIMIT 1").Scan(&caCert)
	if err != nil {
		return ""
	}
	return caCert
}

// GetCAKeyPEM returns the PEM-encoded CA private key from the database.
func (m *Manager) GetCAKeyPEM() string {
	var caKey string
	err := m.db.QueryRow("SELECT ca_key FROM cluster_config LIMIT 1").Scan(&caKey)
	if err != nil {
		return ""
	}
	return caKey
}

// loadTLSConfig loads TLS certificates from the database and builds the TLS config.
func (m *Manager) loadTLSConfig() error {
	var caCert, caKey, nodeCert, nodeKey string
	err := m.db.QueryRow("SELECT ca_cert, ca_key, node_cert, node_key FROM cluster_config LIMIT 1").Scan(
		&caCert, &caKey, &nodeCert, &nodeKey,
	)
	if err != nil {
		return fmt.Errorf("failed to load TLS certs from DB: %w", err)
	}

	if caCert == "" || nodeCert == "" || nodeKey == "" {
		return fmt.Errorf("TLS certificates not configured")
	}

	tlsCfg, err := BuildClusterTLSConfig([]byte(caCert), []byte(nodeCert), []byte(nodeKey), &m.currentCert)
	if err != nil {
		return fmt.Errorf("failed to build TLS config: %w", err)
	}

	// Published in this order on purpose: a reader that picks up the new client
	// must never find the old config still in place behind it.
	m.tlsConfig.Store(tlsCfg)
	m.clusterHTTPClient.Store(&http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: tlsCfg,
		},
	})

	return nil
}

// StartCertRenewal renews the node's certificate within 30 days of its end:
// when the node starts, and every day after.
func (m *Manager) StartCertRenewal(ctx context.Context) {
	m.Spawn(func() {
		m.checkAndRenewCert()
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-m.Stopped():
				return
			case <-ticker.C:
				m.checkAndRenewCert()
			}
		}
	})
}

// caKeyPath is where a node asks another for the CA key.
const caKeyPath = "/api/internal/cluster/ca-key"

// EnsureCAKey asks the other nodes for the cluster's CA key when this one,
// joined with an earlier release, does not hold it, and renews its certificate
// if it was due. This node asks, as the others may not reach it: its
// certificate may have ended.
func (m *Manager) EnsureCAKey(ctx context.Context) {
	var localID, caCert, caKey string
	err := m.db.QueryRowContext(ctx, `SELECT node_id, ca_cert, ca_key FROM cluster_config LIMIT 1`).Scan(&localID, &caCert, &caKey)
	if err != nil || caCert == "" || caKey != "" {
		return
	}
	nodes, err := m.ListNodes(ctx)
	if err != nil {
		return
	}
	for _, node := range nodes {
		if node.ID == localID {
			continue
		}
		var answer struct {
			CAKey string `json:"ca_key"`
		}
		if err := m.askNode(ctx, node, caKeyPath, &answer); err != nil {
			m.log.WithError(err).WithField("node_id", node.ID).Debug("A node did not give the cluster's CA key")
			continue
		}
		if _, err := ParseCertKeyPEM([]byte(caCert), []byte(answer.CAKey)); err != nil {
			continue // it holds none, or not this CA's
		}
		if _, err := m.db.ExecContext(ctx, `UPDATE cluster_config SET ca_key = ?`, answer.CAKey); err != nil {
			m.log.WithError(err).Error("Failed to store the cluster's CA key")
			return
		}
		m.log.WithField("node_id", node.ID).Info("Took the cluster's CA key from another node")
		m.checkAndRenewCert()
		return
	}
}

// checkAndRenewCert checks if the node certificate is expiring soon and renews it.
func (m *Manager) checkAndRenewCert() {
	caCert, caKey, due := m.nodeCertDue()
	if !due || !m.renewNodeCert(caCert, caKey) {
		return
	}
	m.log.Info("Node certificate renewed successfully")

	// Check if CA cert is expiring within 1 year and log a warning
	caExpiring, err := IsCertExpiringSoon([]byte(caCert), 365)
	if err == nil && caExpiring {
		m.log.Warn("Cluster CA certificate is expiring within 1 year — consider regenerating via admin endpoint")
	}
}

// nodeCertDue reads the CA and reports whether the node certificate is due for
// renewal: within 30 days of its end.
func (m *Manager) nodeCertDue() (caCert, caKey string, due bool) {
	var nodeCert string
	err := m.db.QueryRow("SELECT node_cert, ca_cert, ca_key FROM cluster_config LIMIT 1").Scan(
		&nodeCert, &caCert, &caKey,
	)
	if err != nil || nodeCert == "" || caCert == "" || caKey == "" {
		return "", "", false
	}
	expiring, err := IsCertExpiringSoon([]byte(nodeCert), 30)
	if err != nil {
		m.log.WithError(err).Warn("Failed to check certificate expiry")
		return "", "", false
	}
	return caCert, caKey, expiring
}

// renewNodeCert gives the node a new certificate of the CA, stores it and
// serves it. It reports whether it did.
func (m *Manager) renewNodeCert(caCert, caKey string) bool {
	m.log.Info("Node certificate expiring soon, renewing...")

	// The node's name for the new cert, and the address the nodes reach it at,
	// which they check the cert against.
	var nodeName, endpoint string
	if err := m.db.QueryRow(`SELECT c.node_name, n.endpoint FROM cluster_config c JOIN cluster_nodes n ON n.id = c.node_id LIMIT 1`).
		Scan(&nodeName, &endpoint); err != nil {
		m.log.WithError(err).Error("Failed to get node name for cert renewal")
		return false
	}

	// Generate new node cert
	newCertPEM, newKeyPEM, err := GenerateNodeCert([]byte(caCert), []byte(caKey), nodeName, endpoint)
	if err != nil {
		m.log.WithError(err).Error("Failed to generate renewed node certificate")
		return false
	}

	// Parsed before it is stored: the database never holds a certificate the
	// node does not serve.
	newCert, err := ParseCertKeyPEM(newCertPEM, newKeyPEM)
	if err != nil {
		m.log.WithError(err).Error("Failed to parse renewed certificate")
		return false
	}
	_, err = m.db.Exec("UPDATE cluster_config SET node_cert = ?, node_key = ?",
		string(newCertPEM), string(newKeyPEM))
	if err != nil {
		m.log.WithError(err).Error("Failed to store renewed certificate in database")
		return false
	}
	m.currentCert.Store(newCert)
	return true
}

// Close stops the cluster manager and waits for its background goroutines.
func (m *Manager) Close() error {
	m.Stop()
	return nil
}

// GetReplicationFactor returns the cluster-wide replication factor (1, 2, or 3).
// Returns 1 (no replication) if not set.
func (m *Manager) GetReplicationFactor(ctx context.Context) (int, error) {
	val, err := GetGlobalConfig(ctx, m.db, "ha.replication_factor")
	if err != nil {
		// Not set yet — default to 1
		return 1, nil
	}
	factor := 1
	fmt.Sscanf(val, "%d", &factor)
	if factor < 1 || factor > 3 {
		factor = 1
	}
	return factor, nil
}

// SetReplicationFactor persists the cluster-wide replication factor.
// Callers must validate space before calling this.
func (m *Manager) SetReplicationFactor(ctx context.Context, factor int) error {
	if factor < 1 || factor > 3 {
		return fmt.Errorf("invalid replication factor %d: must be 1, 2, or 3", factor)
	}
	return SetGlobalConfig(ctx, m.db, "ha.replication_factor", fmt.Sprintf("%d", factor))
}

// ClusterCanAcceptWrites reports whether enough other nodes take data for a
// write of STANDARD (see canAcceptWrites).
func (m *Manager) ClusterCanAcceptWrites(ctx context.Context) (bool, error) {
	return m.canAcceptWrites(ctx, storageclass.Standard)
}

// canAcceptWrites reports whether enough other nodes take data for a write
// of storage class sc. The nodes of every class count: a class with too few
// nodes keeps its writes on the others.
func (m *Manager) canAcceptWrites(ctx context.Context, sc string) (bool, error) {
	if !m.IsClusterEnabled() {
		return true, nil
	}
	view, err := m.classView(ctx)
	if err != nil {
		return false, fmt.Errorf("get replication factor: %w", err)
	}
	p := view.protection[view.of(sc)]
	if !p.redundant() {
		return true, nil
	}
	// Parity keeps a write on two nodes at least: whole copies when there is
	// no room for its shards.
	neededReplicas := RequiredReplicaAcks(p.Factor)
	if p.Parity {
		neededReplicas = 1
	}
	localID, err := m.GetLocalNodeID(ctx)
	if err != nil {
		return false, fmt.Errorf("get local node id: %w", err)
	}
	healthy, err := m.GetHealthyNodes(ctx)
	if err != nil {
		return false, fmt.Errorf("get healthy nodes: %w", err)
	}
	available := 0
	for _, n := range healthy {
		if n.ID != localID && n.TakesData() {
			available++
		}
	}
	return available >= neededReplicas, nil
}
