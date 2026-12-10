package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/kek"
	"github.com/sirupsen/logrus"
)

// handleInitializeCluster initializes a new cluster
func (s *Server) handleInitializeCluster(w http.ResponseWriter, r *http.Request) {
	if currentUser := s.getAuthUser(r); currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}

	var req struct {
		NodeName    string `json:"node_name"`
		Region      string `json:"region"`
		NodeAddress string `json:"node_address"` // IP address of this node for cluster communication
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.NodeName == "" {
		s.writeError(w, "Node name is required", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.NodeAddress) == "" {
		s.writeError(w, "Node address (IP) is required", http.StatusBadRequest)
		return
	}

	// Derive this node's cluster endpoint. If the admin selected a specific IP
	// (from the network-interfaces list) respect it; otherwise auto-detect.
	nodeClusterEndpoint, err := s.resolveLocalClusterEndpoint(r, req.NodeAddress)
	if err != nil {
		logrus.WithError(err).Error("Failed to resolve local cluster endpoint")
		s.writeError(w, "Failed to determine local cluster address: "+err.Error(), http.StatusInternalServerError)
		return
	}

	clusterToken, err := s.clusterManager.InitializeCluster(r.Context(), req.NodeName, req.Region, nodeClusterEndpoint)
	if err != nil {
		logrus.WithError(err).Error("Failed to initialize cluster")
		s.writeError(w, "Failed to initialize cluster: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// The node that creates a cluster coordinates it from now: a change made
	// right after is made here, not sent to a coordinator still to be chosen.
	if s.leaderMgr != nil {
		if err := s.leaderMgr.LeadNewCluster(r.Context()); err != nil {
			logrus.WithError(err).Warn("The new cluster's node could not take the coordinator's lease yet; it campaigns on its next round")
		}
	}

	// Cluster certs were just generated — restart the cluster listener with TLS and
	// start all cluster background services (health checker, sync managers, etc.).
	bgCtx := s.serverCtx
	if bgCtx == nil {
		bgCtx = context.Background()
	}
	s.goWorker("cluster initialization background services", func() {
		if err := s.enableClusterTLS(); err != nil {
			logrus.WithError(err).Error("Failed to start cluster TLS after initialization")
			return
		}
		s.startClusterBackgroundServices(bgCtx)
	})

	s.writeJSON(w, map[string]interface{}{
		"message":       "Cluster initialized successfully",
		"cluster_token": clusterToken,
		"node_name":     req.NodeName,
		"region":        req.Region,
	})
}

// joinRequest is the join package as it crosses the network: sealed with the
// join code the joining node opened, with the salt the adding node chose.
type joinRequest struct {
	Salt    string `json:"salt"`
	Package string `json:"package"`
}

// joinAnswer is the joining node's answer, sealed with the same key: an
// APIResponse inside.
type joinAnswer struct {
	Sealed string `json:"sealed"`
}

// handleJoinCluster receives the join package of the node that adds this one,
// sealed with the join code this node opened: none other opens it, so it needs
// no session. Its answer is sealed with the same key. It generates this node's
// TLS certificate and starts the cluster TLS listener before answering, so the
// adding node knows the cluster port is ready.
func (s *Server) handleJoinCluster(w http.ResponseWriter, r *http.Request) {
	pkg, key, err := s.openJoinPackage(r)
	if err != nil {
		var refusal *consoleRefusal
		if !errors.As(err, &refusal) {
			logrus.WithError(err).WithField("from", r.RemoteAddr).Warn("Join package refused")
			s.writeError(w, err.Error(), http.StatusForbidden)
			return
		}
		s.writeRefusal(w, err)
		return
	}
	// Every answer from here on is sealed: node A tells by the seal it is ours.
	answer := func(status int, resp APIResponse) {
		plain, _ := json.Marshal(resp)
		sealed, err := sealJoin(key, plain)
		if err != nil {
			s.writeError(w, "Failed to seal the answer", http.StatusInternalServerError)
			return
		}
		s.writeJSONWithStatus(w, status, joinAnswer{Sealed: base64.StdEncoding.EncodeToString(sealed)})
	}
	if err := s.acceptJoin(r.Context(), pkg); err != nil {
		var refusal *consoleRefusal
		if errors.As(err, &refusal) {
			answer(refusal.status, APIResponse{Error: refusal.message})
			return
		}
		answer(http.StatusInternalServerError, APIResponse{Error: err.Error()})
		return
	}
	// Health checks, sync managers and the other cluster services start; a
	// sync.Once makes it safe if they already did.
	bgCtx := s.serverCtx
	if bgCtx == nil {
		bgCtx = context.Background()
	}
	s.goWorker("cluster join background services", func() {
		s.startClusterBackgroundServices(bgCtx)
	})
	answer(http.StatusOK, APIResponse{Success: true, Data: map[string]interface{}{"message": "Join accepted, cluster TLS ready"}})
}

// openJoinPackage opens the join package node A sealed with this node's join
// code, and gives the key that seals the answer. A body it cannot read is a
// refusal; a package the code does not open is the code's error.
func (s *Server) openJoinPackage(r *http.Request) (*cluster.ClusterJoinPackage, []byte, error) {
	var req joinRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, nil, refused(http.StatusBadRequest, "Invalid request body")
	}
	salt, err := base64.StdEncoding.DecodeString(req.Salt)
	if err != nil {
		return nil, nil, refused(http.StatusBadRequest, "Invalid request body")
	}
	sealed, err := base64.StdEncoding.DecodeString(req.Package)
	if err != nil {
		return nil, nil, refused(http.StatusBadRequest, "Invalid request body")
	}
	var pkg cluster.ClusterJoinPackage
	var key []byte
	err = s.joinCode.use(time.Now(), func(code string) bool {
		k, err := joinKey(code, salt)
		if err != nil {
			return false
		}
		plain, err := openJoin(k, sealed)
		if err != nil || json.Unmarshal(plain, &pkg) != nil {
			return false
		}
		key = k
		return true
	})
	if err != nil {
		return nil, nil, err
	}
	return &pkg, key, nil
}

// acceptJoin makes this node, blank and in no cluster, a member: its cert
// from the cluster's CA, the cluster's keys, secret and JWT secret, and its
// cluster TLS port bound, so node A treats it as reachable on its answer.
// All of it is checked before anything is written; a write that still fails
// is undone, and the node can be joined anew.
func (s *Server) acceptJoin(ctx context.Context, pkg *cluster.ClusterJoinPackage) error {
	if err := s.checkJoin(ctx, pkg); err != nil {
		return err
	}
	if err := s.clusterManager.AcceptClusterJoin(ctx, pkg); err != nil {
		logrus.WithError(err).Error("Failed to accept cluster join package")
		s.undoJoin(ctx)
		return fmt.Errorf("Failed to join cluster: %w", err)
	}
	if err := s.adoptClusterSecrets(ctx, pkg); err != nil {
		s.undoJoin(ctx)
		return err
	}
	if err := s.enableClusterTLS(); err != nil {
		logrus.WithError(err).Error("Failed to start cluster TLS after join")
		s.undoJoin(ctx)
		return fmt.Errorf("Failed to start cluster TLS, so this node did not join: %w", err)
	}
	return nil
}

// checkJoin checks this node can take a join package, writing nothing: it is
// in no cluster and holds no data, the package makes it a certificate TLS
// takes, and the cluster's keys and secret can be adopted.
func (s *Server) checkJoin(ctx context.Context, pkg *cluster.ClusterJoinPackage) error {
	if s.clusterManager.IsClusterEnabled() {
		return refused(http.StatusConflict, "this node is already in a cluster")
	}
	held, err := s.heldData(ctx)
	if err != nil {
		return fmt.Errorf("Failed to check the data this node holds: %w", err)
	}
	if len(held) > 0 {
		return refused(http.StatusConflict, "Only a node without data can join a cluster; this node holds "+strings.Join(held, ", "))
	}
	if err := s.clusterManager.CheckJoinPackage(pkg); err != nil {
		return fmt.Errorf("Failed to join cluster: %w", err)
	}
	if len(pkg.EncryptionKeys) > 0 && s.kekStore != nil {
		if err := s.kekStore.CheckClusterKeys(pkg.EncryptionKeys); err != nil {
			return refused(http.StatusConflict, "Failed to join cluster: "+err.Error())
		}
	}
	return nil
}

// adoptClusterSecrets takes the cluster's encryption keys, its secret, with
// which the credentials stored here are encrypted again, and its JWT secret,
// so sessions work across nodes at once.
func (s *Server) adoptClusterSecrets(ctx context.Context, pkg *cluster.ClusterJoinPackage) error {
	if len(pkg.EncryptionKeys) > 0 && s.kekStore != nil {
		if err := s.kekStore.AdoptClusterKeys(pkg.EncryptionKeys); err != nil {
			logrus.WithError(err).Error("Failed to adopt cluster encryption keys")
			return refused(http.StatusConflict, "Failed to join cluster: "+err.Error())
		}
	}
	if pkg.EncryptionSecret != "" && s.encSecret != nil {
		unreadable, err := s.encSecret.Adopt(ctx, pkg.EncryptionSecret)
		if err != nil {
			logrus.WithError(err).Error("Failed to adopt the cluster encryption secret")
			return fmt.Errorf("Failed to join cluster: %w", err)
		}
		if len(unreadable) > 0 {
			logrus.WithField("credentials", unreadable).
				Error("Stored credentials no encryption secret decrypts; enter them again")
		}
	}
	if pkg.JWTSecret != "" {
		if setter, ok := s.authManager.(interface{ SetJWTSecret(string) }); ok {
			setter.SetJWTSecret(pkg.JWTSecret)
		}
	}
	return nil
}

// undoJoin takes back a join this node could not finish.
func (s *Server) undoJoin(ctx context.Context) {
	if err := s.clusterManager.UndoJoin(ctx); err != nil {
		logrus.WithError(err).Error("A join this node could not finish was not undone: remove its cluster configuration before joining it again")
	}
}

// heldData lists what this node holds that keeps it out of a cluster, which
// takes only nodes without data: buckets, and what was created on it. Its
// first administrator, settings, keys and shipped policies are not data.
func (s *Server) heldData(ctx context.Context) ([]string, error) {
	var held []string
	add := func(n int, one, many string) {
		switch {
		case n == 1:
			held = append(held, "1 "+one)
		case n > 1:
			held = append(held, fmt.Sprintf("%d %s", n, many))
		}
	}
	buckets, err := s.bucketManager.ListBuckets(ctx, "")
	if err != nil {
		return nil, err
	}
	add(len(buckets), "bucket", "buckets")
	for _, c := range []struct{ query, one, many string }{
		{`SELECT COUNT(*) FROM tenants`, "tenant", "tenants"},
		{`SELECT MAX(COUNT(*) - 1, 0) FROM users`, "user besides the administrator", "users besides the administrator"},
		{`SELECT COUNT(*) FROM access_keys`, "access key", "access keys"},
		{`SELECT COUNT(*) FROM groups`, "group", "groups"},
		{`SELECT COUNT(*) FROM identity_providers`, "identity provider", "identity providers"},
		{`SELECT COUNT(*) FROM iam_policies WHERE is_builtin = 0`, "IAM policy", "IAM policies"},
		{`SELECT COUNT(*) FROM iam_roles WHERE COALESCE(assume_role_policy, '') != ''`, "IAM role", "IAM roles"},
		{`SELECT COUNT(*) FROM shares`, "share", "shares"},
		{`SELECT COUNT(*) FROM replication_rules`, "replication rule", "replication rules"},
	} {
		var n int
		if err := s.db.QueryRowContext(ctx, c.query).Scan(&n); err != nil {
			return nil, err
		}
		add(n, c.one, c.many)
	}
	return held, nil
}

// handleLeaveCluster removes this node from the cluster
func (s *Server) handleLeaveCluster(w http.ResponseWriter, r *http.Request) {
	if currentUser := s.getAuthUser(r); currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}

	// The other nodes remove this one before it leaves.
	if s.globalConfigSyncMgr != nil && s.clusterManager.IsClusterEnabled() {
		if err := s.globalConfigSyncMgr.AnnounceLeave(r.Context()); err != nil {
			logrus.WithError(err).Warn("Failed to tell the other nodes this one leaves the cluster")
		}
	}
	err := s.clusterManager.LeaveCluster(r.Context())
	if err != nil {
		logrus.WithError(err).Error("Failed to leave cluster")
		s.writeError(w, "Failed to leave cluster: "+err.Error(), http.StatusInternalServerError)
		return
	}

	s.writeJSON(w, map[string]interface{}{
		"message": "Successfully left cluster",
	})
}

// handleGetClusterStatus gets the overall cluster status
func (s *Server) handleGetClusterStatus(w http.ResponseWriter, r *http.Request) {
	status, err := s.clusterManager.GetClusterStatus(r.Context())
	if err != nil {
		logrus.WithError(err).Error("Failed to get cluster status")
		s.writeError(w, "Failed to get cluster status: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Every node holds every bucket.
	if s.bucketManager != nil {
		if buckets, err := s.bucketManager.ListBuckets(r.Context(), ""); err == nil {
			status.TotalBuckets = len(buckets)
		}
	}

	s.writeJSON(w, status)
}

// handleGetClusterToken returns the cluster token (global admin only)
func (s *Server) handleGetClusterToken(w http.ResponseWriter, r *http.Request) {
	currentUser := s.getAuthUser(r)
	if currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}

	config, err := s.clusterManager.GetConfig(r.Context())
	if err != nil {
		s.writeError(w, "Cluster not initialized", http.StatusBadRequest)
		return
	}

	s.writeJSON(w, map[string]string{
		"cluster_token": config.ClusterToken,
	})
}

// handleGetClusterConfig gets this node's cluster configuration
func (s *Server) handleGetClusterConfig(w http.ResponseWriter, r *http.Request) {
	config, err := s.clusterManager.GetConfig(r.Context())
	if err != nil {
		// If cluster is not initialized, return a default standalone config
		if err.Error() == "cluster not initialized" {
			s.writeJSON(w, map[string]interface{}{
				"is_cluster_enabled": false,
				"node_id":            "",
				"node_name":          "",
				"cluster_token":      "",
				"region":             "",
				"created_at":         0,
			})
			return
		}
		logrus.WithError(err).Error("Failed to get cluster config")
		s.writeError(w, "Failed to get cluster config: "+err.Error(), http.StatusInternalServerError)
		return
	}

	s.writeJSON(w, config)
}

// clusterNodeResponse is the JSON shape returned by handleListClusterNodes.
// It adds an is_local flag on top of the standard cluster.Node fields.
type clusterNodeResponse struct {
	cluster.Node
	IsLocal bool `json:"is_local"`
	// IsCoordinator tells whether the node holds the coordinator's lease, as
	// this node knows it; none does while the nodes elect one.
	IsCoordinator bool `json:"is_coordinator"`
	// EncryptionSecretMatches tells whether the node holds this node's
	// encryption secret; absent when the node could not be asked.
	EncryptionSecretMatches *bool `json:"encryption_secret_matches,omitempty"`
}

// handleListClusterNodes lists all nodes in the cluster.
// The local node is enriched with live OS disk stats and flagged with is_local=true,
// since the local entry in the DB starts at zero and is not updated by health checks.
func (s *Server) handleListClusterNodes(w http.ResponseWriter, r *http.Request) {
	if currentUser := s.getAuthUser(r); currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}
	nodes, err := s.clusterManager.ListNodes(r.Context())
	if err != nil {
		logrus.WithError(err).Error("Failed to list cluster nodes")
		s.writeError(w, "Failed to list cluster nodes: "+err.Error(), http.StatusInternalServerError)
		return
	}

	localNodeID, _ := s.clusterManager.GetLocalNodeID(r.Context())
	coordinator := ""
	if s.leaderMgr != nil {
		coordinator = s.leaderMgr.LiveLeaseHolder(r.Context())
	}

	enriched := make([]clusterNodeResponse, 0, len(nodes))
	for _, n := range nodes {
		entry := clusterNodeResponse{Node: *n, IsLocal: n.ID == localNodeID, IsCoordinator: coordinator != "" && n.ID == coordinator}
		if entry.IsLocal {
			// Replace DB capacity (starts at zero) with live OS disk stats
			if diskStats, diskErr := s.systemMetrics.GetDiskUsage(); diskErr == nil && diskStats != nil {
				entry.Node.CapacityTotal = int64(diskStats.TotalBytes)
				entry.Node.CapacityUsed = int64(diskStats.UsedBytes)
			}
		}
		enriched = append(enriched, entry)
	}
	s.compareEncryptionSecrets(r.Context(), enriched)

	s.writeJSON(w, map[string]interface{}{
		"nodes": enriched,
		"total": len(enriched),
	})
}

// compareEncryptionSecrets asks every healthy node for the fingerprint of its
// encryption secret and records whether it matches this node's.
func (s *Server) compareEncryptionSecrets(ctx context.Context, nodes []clusterNodeResponse) {
	if s.encSecret == nil {
		return
	}
	own := s.encSecret.Fingerprint()
	var wg sync.WaitGroup
	for i := range nodes {
		e := &nodes[i]
		if e.IsLocal {
			matches := true
			e.EncryptionSecretMatches = &matches
			continue
		}
		if e.Node.HealthStatus != cluster.HealthStatusHealthy {
			continue
		}
		wg.Add(1)
		go func(e *clusterNodeResponse) {
			defer wg.Done()
			node := e.Node
			if fingerprint, err := s.clusterManager.EncryptionSecretFingerprint(ctx, &node); err == nil {
				matches := fingerprint == own
				e.EncryptionSecretMatches = &matches
			}
		}(e)
	}
	wg.Wait()
}

// handleAddClusterNode adds a node in no cluster to this cluster with the join
// code its administrator opened on it: the join package is sealed with the
// code, and the node's answer is read only when the same code opens it.
func (s *Server) handleAddClusterNode(w http.ResponseWriter, r *http.Request) {
	if currentUser := s.getAuthUser(r); currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}
	req, err := addNodeRequestOf(r)
	if err != nil {
		s.writeRefusal(w, err)
		return
	}
	pkg, newNode, err := s.joinPackageFor(r.Context(), req)
	if err != nil {
		s.writeRefusal(w, err)
		return
	}
	// B is sent the package only once this node knows it can record B: a
	// join either side cannot finish is not started.
	if err := s.clusterManager.CheckAddNode(r.Context(), newNode); err != nil {
		logrus.WithError(err).Error("A new node could not be recorded: its join is not started")
		s.writeError(w, "This node could not record the new node, so it was not added: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := pushJoinPackage(r.Context(), req, pkg); err != nil {
		s.writeRefusal(w, err)
		return
	}
	// Node B answered 200 only after its TLS port was bound: it is recorded
	// here, or it is no node of this cluster.
	if err := s.clusterManager.AddNode(r.Context(), newNode); err != nil {
		logrus.WithError(err).Error("Failed to register new node in cluster after successful join")
		s.writeError(w, "The node joined, but this node could not record it: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// Every member learns of B now, and B gets users, access keys and tenants
	// now, not at the next periodic sync.
	bgCtx := s.serverCtx
	if bgCtx == nil {
		bgCtx = context.Background()
	}
	s.goWorker("broadcast new cluster node", func() {
		s.broadcastNewNodeToCluster(bgCtx, newNode)
	})
	s.goWorker("kickstart new node sync", func() {
		s.kickstartNewNodeSync(bgCtx, newNode)
	})
	logrus.WithField("endpoint", req.endpoint).Info("Remote node joined cluster successfully")
	s.writeJSON(w, map[string]interface{}{
		"message": "Node added to cluster successfully",
	})
}

// addNodeRequest is a node to add: its console address, its join code
// normalized, and the name it is given.
type addNodeRequest struct {
	endpoint, code, name string
}

// addNodeRequestOf reads the node to add: an address and a join code valid.
func addNodeRequestOf(r *http.Request) (addNodeRequest, error) {
	var req struct {
		Endpoint string `json:"endpoint"`
		JoinCode string `json:"join_code"`
		NodeName string `json:"node_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return addNodeRequest{}, refused(http.StatusBadRequest, "Invalid request body")
	}
	if req.Endpoint == "" || req.JoinCode == "" {
		return addNodeRequest{}, refused(http.StatusBadRequest, "Endpoint and join code are required")
	}
	code := normalizeJoinCode(req.JoinCode)
	if !validJoinCode(code) {
		return addNodeRequest{}, refused(http.StatusBadRequest, "The join code is not valid: copy it from the new node's Cluster page")
	}
	// B's console address, on port 8081 when none is given.
	console, err := parseNodeAddress(req.Endpoint, "8081")
	if err != nil {
		return addNodeRequest{}, refused(http.StatusBadRequest, "Invalid node address: "+err.Error())
	}
	return addNodeRequest{endpoint: console, code: code, name: req.NodeName}, nil
}

// joinPackageFor builds what node B needs to join: its ID and name, the
// cluster's token, CA and secrets, its own addresses and the nodes it joins.
func (s *Server) joinPackageFor(ctx context.Context, req addNodeRequest) (cluster.ClusterJoinPackage, *cluster.Node, error) {
	var pkg cluster.ClusterJoinPackage
	config, err := s.clusterManager.GetConfig(ctx)
	if err != nil {
		return pkg, nil, refused(http.StatusBadRequest, "Cluster not initialized")
	}
	caCertPEM, caKeyPEM := s.clusterManager.GetCACertPEM(), s.clusterManager.GetCAKeyPEM()
	if caCertPEM == "" || caKeyPEM == "" {
		return pkg, nil, refused(http.StatusInternalServerError, "Cluster CA certificates not available")
	}
	// A JWT secret only stored when it was generated: none is no error.
	var jwtSecret string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM system_settings WHERE key = ?`, "jwt_secret").Scan(&jwtSecret); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return pkg, nil, refused(http.StatusInternalServerError, "Failed to read the cluster's JWT secret: "+err.Error())
	}
	nodes, err := s.clusterManager.ListNodes(ctx)
	if err != nil {
		logrus.WithError(err).Error("Failed to list cluster nodes")
		return pkg, nil, refused(http.StatusInternalServerError, "Failed to list cluster nodes: "+err.Error())
	}
	// A cluster-shared KEK, made on the first join: every node wraps new
	// objects with the same key, the basis for ciphertext HA replication.
	var clusterKeys []kek.KeyRecord
	if s.kekStore != nil {
		if clusterKeys, err = s.kekStore.EnsureClusterKey(); err != nil {
			logrus.WithError(err).Error("Failed to ensure cluster encryption KEK")
			return pkg, nil, refused(http.StatusInternalServerError, "Failed to prepare cluster encryption key: "+err.Error())
		}
	}
	nodeID := uuid.New().String()
	node := &cluster.Node{
		ID:        nodeID,
		Name:      cmp.Or(req.name, fmt.Sprintf("node-%s", nodeID[:8])),
		Endpoint:  s.remoteClusterURL(req.endpoint),
		APIURL:    s.remoteClusterURL(req.endpoint), // B takes S3 requests from the other nodes on its cluster port
		NodeToken: config.ClusterToken,
		Region:    config.Region,
		Priority:  5,
	}
	// B makes its own cert and key with the CA once it gets the package: the
	// CA key lets it sign one with its own IP in the SANs.
	pkg = cluster.ClusterJoinPackage{
		NodeID:         node.ID,
		NodeName:       node.Name,
		ClusterToken:   config.ClusterToken,
		Region:         config.Region,
		CACertPEM:      caCertPEM,
		CAKeyPEM:       caKeyPEM,
		JWTSecret:      jwtSecret,
		SelfEndpoint:   node.Endpoint,
		APIURL:         node.APIURL,
		Nodes:          cluster.NodesToJoinPackage(nodes),
		EncryptionKeys: clusterKeys,
	}
	if s.encSecret != nil {
		pkg.EncryptionSecret = s.encSecret.Current()
	}
	return pkg, node, nil
}

// pushStateAsCoordinator sends this node's state to every node that answers,
// as it becomes the coordinator: no node waits for the next periodic sync to
// hold what the coordinator holds, and what is older than a node's own copy
// is not taken there.
func (s *Server) pushStateAsCoordinator(ctx context.Context) {
	localID, err := s.clusterManager.GetLocalNodeID(ctx)
	if err != nil {
		logrus.WithError(err).Warn("New coordinator: could not read this node's ID to push its state")
		return
	}
	nodes, err := s.clusterManager.GetHealthyNodes(ctx)
	if err != nil {
		logrus.WithError(err).Warn("New coordinator: could not list the nodes to push its state to")
		return
	}
	for _, node := range nodes {
		if node.ID != localID {
			s.kickstartNewNodeSync(ctx, node)
		}
	}
}

// remoteClusterURL is B's inter-node address: its console's host, on the
// cluster port this node uses.
func (s *Server) remoteClusterURL(consoleURL string) string {
	port := "8082"
	if s.config.ClusterListen != "" {
		if _, p, err := net.SplitHostPort(s.config.ClusterListen); err == nil && p != "" {
			port = p
		}
	}
	return "https://" + net.JoinHostPort(hostOf(consoleURL), port)
}

func hostOf(rawURL string) string {
	parsed, _ := url.Parse(rawURL)
	return parsed.Hostname()
}

// pushJoinPackage sends B its join package through its console, sealed with
// its join code, and opens B's sealed answer. A standalone node may serve its
// console without TLS, or with a certificate no CA vouches for: the seal, not
// TLS, keeps the package secret and tells whether the answer is B's.
func pushJoinPackage(ctx context.Context, req addNodeRequest, pkg cluster.ClusterJoinPackage) error {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return refused(http.StatusInternalServerError, "Failed to seal the join package")
	}
	key, err := joinKey(req.code, salt)
	if err != nil {
		return refused(http.StatusInternalServerError, "Failed to seal the join package")
	}
	plain, _ := json.Marshal(pkg) //nolint:gosec // G117: sealed before it is sent
	sealed, err := sealJoin(key, plain)
	if err != nil {
		return refused(http.StatusInternalServerError, "Failed to seal the join package")
	}
	joinPayload, _ := json.Marshal(joinRequest{
		Salt:    base64.StdEncoding.EncodeToString(salt),
		Package: base64.StdEncoding.EncodeToString(sealed),
	})
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // G402: the join package is sealed with the join code
		},
	}
	joinReq, _ := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(req.endpoint, "/")+"/api/v1/cluster/join", bytes.NewReader(joinPayload))
	joinReq.Header.Set("Content-Type", "application/json")
	joinResp, err := client.Do(joinReq)
	if err != nil {
		logrus.WithError(err).Error("Failed to send join package to remote node")
		return refused(http.StatusBadGateway, "Failed to send join package to remote node: "+err.Error())
	}
	defer joinResp.Body.Close()
	body, _ := io.ReadAll(joinResp.Body)
	answer, err := openJoinAnswer(key, joinResp.StatusCode, body)
	if err != nil {
		return err
	}
	switch {
	case joinResp.StatusCode == http.StatusOK && answer.Success:
		return nil
	case joinResp.StatusCode == http.StatusConflict:
		return refused(http.StatusConflict, "Remote node refused to join the cluster: "+answer.Error)
	}
	return refused(http.StatusBadGateway, "Remote node failed to join cluster: "+answer.Error)
}

// openJoinAnswer opens B's answer sealed with the join code. One not sealed is
// B refusing the code, or something that is not B answering.
func openJoinAnswer(key []byte, status int, body []byte) (APIResponse, error) {
	var sealedAnswer joinAnswer
	var answer APIResponse
	if json.Unmarshal(body, &sealedAnswer) != nil || sealedAnswer.Sealed == "" {
		var refusal APIResponse
		if status == http.StatusForbidden && json.Unmarshal(body, &refusal) == nil && refusal.Error != "" {
			return answer, refused(http.StatusConflict, "Remote node refused the join code: "+refusal.Error)
		}
		return answer, refused(http.StatusBadGateway, "The answer did not come from the node with this join code")
	}
	opened, err := base64.StdEncoding.DecodeString(sealedAnswer.Sealed)
	if err == nil {
		opened, err = openJoin(key, opened)
	}
	if err != nil || json.Unmarshal(opened, &answer) != nil {
		return answer, refused(http.StatusBadGateway, "The answer did not come from the node with this join code")
	}
	return answer, nil
}

// handleGetClusterNode gets details of a specific node
func (s *Server) handleGetClusterNode(w http.ResponseWriter, r *http.Request) {
	if currentUser := s.getAuthUser(r); currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}
	vars := mux.Vars(r)
	nodeID := vars["nodeId"]

	node, err := s.clusterManager.GetNode(r.Context(), nodeID)
	if err != nil {
		logrus.WithError(err).Error("Failed to get cluster node")
		s.writeError(w, "Failed to get cluster node: "+err.Error(), http.StatusNotFound)
		return
	}

	s.writeJSON(w, node)
}

// handleUpdateClusterNode updates a node's information
func (s *Server) handleUpdateClusterNode(w http.ResponseWriter, r *http.Request) {
	if currentUser := s.getAuthUser(r); currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}

	vars := mux.Vars(r)
	nodeID := vars["nodeId"]

	var node cluster.Node
	if err := json.NewDecoder(r.Body).Decode(&node); err != nil {
		s.writeError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	node.ID = nodeID

	err := s.clusterManager.UpdateNode(r.Context(), &node)
	if err != nil {
		logrus.WithError(err).Error("Failed to update cluster node")
		s.writeError(w, "Failed to update cluster node: "+err.Error(), http.StatusInternalServerError)
		return
	}

	s.writeJSON(w, map[string]interface{}{
		"message": "Node updated successfully",
	})
}

// handleRemoveClusterNode removes a node from the cluster
func (s *Server) handleRemoveClusterNode(w http.ResponseWriter, r *http.Request) {
	if currentUser := s.getAuthUser(r); currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}

	vars := mux.Vars(r)
	nodeID := vars["nodeId"]

	// Prevent removing the local node
	config, err := s.clusterManager.GetConfig(r.Context())
	if err == nil && config.NodeID == nodeID {
		s.writeError(w, "Cannot remove the local node from its own cluster. Use 'Leave Cluster' instead.", http.StatusBadRequest)
		return
	}

	err = s.clusterManager.RemoveNode(r.Context(), nodeID)
	if err != nil {
		logrus.WithError(err).Error("Failed to remove cluster node")
		s.writeError(w, "Failed to remove cluster node: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// The other nodes remove it too; the node itself leaves the cluster when
	// they answer it that it was removed.
	s.syncMembershipNow()

	s.writeJSON(w, map[string]interface{}{
		"message": "Node removed successfully",
	})
}

// handleCheckNodeHealth performs a health check on a specific node
func (s *Server) handleCheckNodeHealth(w http.ResponseWriter, r *http.Request) {
	if currentUser := s.getAuthUser(r); currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}
	vars := mux.Vars(r)
	nodeID := vars["nodeId"]

	healthStatus, err := s.clusterManager.CheckNodeHealth(r.Context(), nodeID)
	if err != nil {
		logrus.WithError(err).Error("Failed to check node health")
		s.writeError(w, "Failed to check node health: "+err.Error(), http.StatusInternalServerError)
		return
	}

	s.writeJSON(w, healthStatus)
}

// handleGetBucketReplicas gets replication info for a specific bucket
func (s *Server) handleGetBucketReplicas(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	if !s.requireConsoleBucketS3Action(w, r, bucketName, auth.ActionGetBucketReplication,
		"You do not have permission to read replication rules for this bucket") {
		return
	}

	user, _ := auth.GetUserFromContext(r.Context())
	bucketTenantID := s.resolveConsoleBucketTenantID(r, bucketName, user)

	rules, err := s.replicationManager.GetRulesForBucket(r.Context(), bucketName)
	if err != nil {
		logrus.WithError(err).Error("Failed to get replication rules")
		s.writeError(w, "Failed to get replication rules: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Reshaped rather than returned as-is: the rule struct carries the
	// destination secret, and a response is not the place to decide field by
	// field what may be seen. Only what a replica view needs is sent.
	type replicaView struct {
		ID                  string `json:"id"`
		SourceBucket        string `json:"source_bucket"`
		DestinationEndpoint string `json:"destination_endpoint"`
		DestinationBucket   string `json:"destination_bucket"`
		Enabled             bool   `json:"enabled"`
	}

	views := make([]replicaView, 0, len(rules))
	for _, rule := range rules {
		if rule.TenantID != bucketTenantID {
			continue
		}
		views = append(views, replicaView{
			ID:                  rule.ID,
			SourceBucket:        rule.SourceBucket,
			DestinationEndpoint: rule.DestinationEndpoint,
			DestinationBucket:   rule.DestinationBucket,
			Enabled:             rule.Enabled,
		})
	}

	s.writeJSON(w, map[string]interface{}{
		"bucket": bucketName,
		"rules":  views,
		"total":  len(views),
	})
}

// handleRegisterPeerNode receives a new peer node registration from another cluster member.
// HMAC-authenticated (cluster auth middleware). Idempotent — safe to call multiple times.
func (s *Server) handleRegisterPeerNode(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Endpoint  string `json:"endpoint"`
		APIURL    string `json:"api_url"`
		NodeToken string `json:"node_token"`
		Region    string `json:"region"`
		Priority  int    `json:"priority"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if payload.ID == "" || payload.Endpoint == "" {
		http.Error(w, "Node ID and endpoint are required", http.StatusBadRequest)
		return
	}

	node := &cluster.Node{
		ID:       payload.ID,
		Name:     payload.Name,
		Endpoint: payload.Endpoint,
		APIURL:   payload.APIURL,
		Region:   payload.Region,
		Priority: payload.Priority,
	}
	node.NodeToken = payload.NodeToken

	if err := s.clusterManager.AddNode(r.Context(), node); err != nil {
		logrus.WithError(err).WithField("node_id", payload.ID).Error("Failed to register peer node")
		http.Error(w, "Failed to register node: "+err.Error(), http.StatusInternalServerError)
		return
	}

	logrus.WithFields(logrus.Fields{
		"node_id":   payload.ID,
		"node_name": payload.Name,
	}).Info("Peer node registered via broadcast")
	w.WriteHeader(http.StatusOK)
}

// broadcastNewNodeToCluster notifies all existing cluster members (except self and the new node)
// about the new node so every member's registry is immediately up to date.
// Runs in a goroutine — best-effort, logs but does not block the caller.
func (s *Server) broadcastNewNodeToCluster(ctx context.Context, newNode *cluster.Node) {
	localNodeID, err := s.clusterManager.GetLocalNodeID(ctx)
	if err != nil {
		logrus.WithError(err).Error("broadcastNewNode: failed to get local node ID")
		return
	}
	localNodeToken, err := s.clusterManager.GetLocalNodeToken(ctx)
	if err != nil {
		logrus.WithError(err).Error("broadcastNewNode: failed to get local node token")
		return
	}

	nodes, err := s.clusterManager.ListNodes(ctx)
	if err != nil {
		logrus.WithError(err).Error("broadcastNewNode: failed to list nodes")
		return
	}

	proxyClient := cluster.NewProxyClient(s.clusterManager.GetTLSConfig())

	// Serialize with node_token explicitly (Node.NodeToken is json:"-")
	type nodePayload struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Endpoint  string `json:"endpoint"`
		APIURL    string `json:"api_url"`
		NodeToken string `json:"node_token"`
		Region    string `json:"region"`
		Priority  int    `json:"priority"`
	}
	body, _ := json.Marshal(nodePayload{
		ID:        newNode.ID,
		Name:      newNode.Name,
		Endpoint:  newNode.Endpoint,
		APIURL:    newNode.APIURL,
		NodeToken: newNode.NodeToken,
		Region:    newNode.Region,
		Priority:  newNode.Priority,
	})

	for _, node := range nodes {
		if node.ID == newNode.ID || node.ID == localNodeID {
			continue
		}

		url := strings.TrimRight(node.Endpoint, "/") + "/api/internal/cluster/peer-node"
		req, err := proxyClient.CreateAuthenticatedRequest(ctx, "POST", url, bytes.NewReader(body), localNodeID, localNodeToken)
		if err != nil {
			logrus.WithError(err).WithField("target_node", node.ID).Warn("broadcastNewNode: failed to create request")
			continue
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := proxyClient.DoAuthenticatedRequest(req)
		if err != nil {
			logrus.WithError(err).WithField("target_node", node.ID).Warn("broadcastNewNode: request failed")
			continue
		}
		resp.Body.Close()

		logrus.WithFields(logrus.Fields{
			"new_node":    newNode.ID,
			"target_node": node.ID,
		}).Info("New node broadcast to cluster member")
	}
}

// resolveLocalClusterEndpoint returns this node's cluster endpoint: an IP
// address, found when no setting names one, on the cluster port.
func (s *Server) resolveLocalClusterEndpoint(r *http.Request, overrideAddr string) (string, error) {
	host, port := clusterHostPort(overrideAddr, s.config.ClusterAdvertiseAddress, s.config.ClusterListen)
	if host == "" {
		// The local IP a UDP "connection" goes out from; no traffic is sent.
		conn, err := net.Dial("udp4", "8.8.8.8:80")
		if err != nil {
			return "", fmt.Errorf("unable to determine local IP: %w", err)
		}
		defer conn.Close()
		host = conn.LocalAddr().(*net.UDPAddr).IP.String()
	}
	if net.ParseIP(host) == nil {
		return "", fmt.Errorf("invalid IP address: %s", host)
	}
	return "https://" + net.JoinHostPort(host, port), nil
}

// clusterHostPort is this node's inter-node host and port: the address given,
// else the one advertised (Docker, Kubernetes), else the cluster listener's
// host when it names one; the port is the listener's, 8082 without one.
func clusterHostPort(override, advertise, listen string) (host, port string) {
	host, port = cmp.Or(strings.TrimSpace(override), strings.TrimSpace(advertise)), "8082"
	if listen == "" {
		return host, port
	}
	if h, p, err := net.SplitHostPort(listen); err == nil {
		port = cmp.Or(p, port)
		if host == "" && h != "0.0.0.0" && h != "::" {
			host = h
		}
	}
	return host, port
}

// parseNodeAddress parses a user-provided node address into a full URL.
func parseNodeAddress(input, defaultPort string) (string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", fmt.Errorf("address is required")
	}

	// If no scheme, prepend http:// so url.Parse works correctly
	raw := input
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid address: %w", err)
	}

	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("host is empty")
	}
	if host == "169.254.169.254" {
		return "", fmt.Errorf("address resolves to a cloud metadata address")
	}

	port := u.Port()
	if port == "" {
		port = defaultPort
	}

	return u.Scheme + "://" + host + ":" + port, nil
}

// kickstartNewNodeSync checks the new node's health, so the sync loops target
// it, and sends it everything the cluster holds without waiting for their next
// tick.
func (s *Server) kickstartNewNodeSync(ctx context.Context, newNode *cluster.Node) {
	// Health check marks the node healthy in the DB immediately.
	if _, err := s.clusterManager.CheckNodeHealth(ctx, newNode.ID); err != nil {
		logrus.WithError(err).WithField("node_id", newNode.ID).Warn("kickstartNewNodeSync: health check failed, sync may be delayed")
	}

	// The node emptied itself: it is sent everything the cluster holds.
	if s.settingsSyncMgr != nil {
		s.settingsSyncMgr.SyncToNode(ctx, newNode)
	}
	if s.globalConfigSyncMgr != nil {
		s.globalConfigSyncMgr.SyncNow(ctx)
	}
	if s.deletionLogSyncMgr != nil {
		s.deletionLogSyncMgr.SyncNow(ctx)
	}

	// Push tenants first (users may belong to tenants).
	if s.tenantSyncMgr != nil {
		s.tenantSyncMgr.SyncToNode(ctx, newNode)
	}

	// Push all users so that authentication works on the new node immediately.
	if s.userSyncMgr != nil {
		s.userSyncMgr.SyncToNode(ctx, newNode)
	}

	// Push all access keys so that S3 API calls work from both nodes immediately.
	if s.accessKeySyncMgr != nil {
		s.accessKeySyncMgr.SyncToNode(ctx, newNode)
	}

	// Push active temporary credentials so in-flight STS sessions keep working.
	if s.consoleSessionSync != nil {
		s.consoleSessionSync.SyncToNode(ctx, newNode)
	}
	if s.stsSessionSyncMgr != nil {
		s.stsSessionSyncMgr.SyncToNode(ctx, newNode)
	}

	// Push IAM policies and roles. Without them a synchronized credential would
	// arrive on the new node with no permissions attached to it.
	if s.iamSyncMgr != nil {
		s.iamSyncMgr.SyncToNode(ctx, newNode)
	}

	// Push all groups + memberships so that group-based bucket permissions resolve immediately.
	if s.groupSyncMgr != nil {
		s.groupSyncMgr.SyncToNode(ctx, newNode)
	}
	if s.bucketPermissionSyncMgr != nil {
		s.bucketPermissionSyncMgr.TriggerSync(ctx)
	}
	if s.idpProviderSyncMgr != nil {
		s.idpProviderSyncMgr.TriggerSync(ctx)
	}
	if s.groupMappingSyncMgr != nil {
		s.groupMappingSyncMgr.TriggerSync(ctx)
	}

	// The node is sent every bucket and the entry of every object; it has none
	// of them.
	if s.haSyncWorker != nil {
		s.haSyncWorker.Trigger(ctx)
	}

	logrus.WithFields(logrus.Fields{
		"node_id":   newNode.ID,
		"node_name": newNode.Name,
	}).Info("kickstartNewNodeSync: initial data push to new node completed")
}
