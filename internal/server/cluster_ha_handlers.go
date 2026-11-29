package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/erasure"
	"github.com/maxiofs/maxiofs/internal/storageclass"
	"github.com/sirupsen/logrus"
)

// handleGetClusterHA returns how the cluster keeps its data — the replication
// factor, or parity with the shards of a write — and node status.
// GET /cluster/ha
func (s *Server) handleGetClusterHA(w http.ResponseWriter, r *http.Request) {
	if currentUser := s.getAuthUser(r); currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}

	if !s.clusterManager.IsClusterEnabled() {
		s.writeError(w, "Cluster is not enabled", http.StatusBadRequest)
		return
	}

	protection, err := s.clusterManager.GetProtection(r.Context())
	if err != nil {
		s.writeError(w, "Failed to get replication factor: "+err.Error(), http.StatusInternalServerError)
		return
	}
	factor := protection.Factor

	// Refresh all nodes' capacity by running a health check on each before listing.
	allNodes, _ := s.clusterManager.ListNodes(r.Context())
	for _, n := range allNodes {
		s.clusterManager.CheckNodeHealth(r.Context(), n.ID) //nolint:errcheck
	}

	nodes, err := s.clusterManager.ListNodes(r.Context())
	if err != nil {
		s.writeError(w, "Failed to list nodes: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// The cluster's protection is STANDARD's: its room and the failures it
	// survives are those of its nodes (see the storage classes).
	classes, err := s.clusterManager.StorageClassStatus(r.Context())
	if err != nil || len(classes) == 0 {
		s.writeError(w, "Failed to read the storage classes", http.StatusInternalServerError)
		return
	}
	standard := classes[0]
	totalBytes, usableBytes := standard.TotalBytes, standard.UsableBytes
	toleratedFailures := standard.ToleratedFailures
	dataShards, parityShards := standard.DataShards, standard.ParityShards

	type nodeStatus struct {
		ID            string `json:"id"`
		Name          string `json:"name"`
		HealthStatus  string `json:"health_status"`
		CapacityTotal int64  `json:"capacity_total"`
		CapacityUsed  int64  `json:"capacity_used"`
		CapacityFree  int64  `json:"capacity_free"`
		Drained       bool   `json:"drained"`
		StorageClass  string `json:"storage_class"`
		// DrainProgress is how far a node being drained is in moving its
		// objects.
		DrainProgress *cluster.DrainProgress `json:"drain_progress,omitempty"`
	}

	var localNodeID string
	if cfg, cfgErr := s.clusterManager.GetConfig(r.Context()); cfgErr == nil {
		localNodeID = cfg.NodeID
	}

	nodeStatuses := make([]nodeStatus, 0, len(nodes))
	for _, n := range nodes {
		st := nodeStatus{
			ID:            n.ID,
			Name:          n.Name,
			HealthStatus:  n.HealthStatus,
			CapacityTotal: n.CapacityTotal,
			CapacityUsed:  n.CapacityUsed,
			CapacityFree:  n.CapacityTotal - n.CapacityUsed,
			Drained:       n.Drained,
			StorageClass:  s.clusterManager.NodeStorageClass(r.Context(), n),
		}
		if n.Drained && n.HealthStatus != cluster.HealthStatusDead {
			if n.ID == localNodeID && s.haSyncWorker != nil {
				st.DrainProgress = s.haSyncWorker.DrainProgress()
			} else {
				st.DrainProgress = s.clusterManager.DrainProgressOf(n.ID)
			}
		}
		nodeStatuses = append(nodeStatuses, st)
	}

	s.writeJSON(w, map[string]interface{}{
		"replication_factor": factor,
		"parity":             protection.Parity,
		"data_shards":        dataShards,
		"parity_shards":      parityShards,
		"node_count":         len(nodes),
		"standard_nodes":     standard.Nodes,
		"storage_classes":    len(classes),
		"tolerated_failures": toleratedFailures,
		"total_bytes":        totalBytes,
		"usable_bytes":       usableBytes,
		"local_node_id":      localNodeID,
		"nodes":              nodeStatuses,
	})
}

// handleGetHASyncJobs returns all HA initial-sync and delta-sync job records.
// GET /cluster/ha/sync-jobs
func (s *Server) handleGetHASyncJobs(w http.ResponseWriter, r *http.Request) {
	if currentUser := s.getAuthUser(r); currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}
	if s.haSyncWorker == nil {
		s.writeJSON(w, map[string]interface{}{"sync_jobs": []struct{}{}})
		return
	}
	jobs, err := s.haSyncWorker.GetSyncJobs(r.Context())
	if err != nil {
		s.writeError(w, "Failed to get sync jobs: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if jobs == nil {
		jobs = []cluster.SyncJobStatus{}
	}
	s.writeJSON(w, map[string]interface{}{"sync_jobs": jobs})
}

// handleGetHAScrubStatus returns the most recent anti-entropy scrubber runs
// plus the in-progress checkpoint when a cycle is active.
// GET /cluster/ha/scrub-status
func (s *Server) handleGetHAScrubStatus(w http.ResponseWriter, r *http.Request) {
	if currentUser := s.getAuthUser(r); currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}
	if s.antiEntropyScrubber == nil {
		s.writeJSON(w, map[string]interface{}{"runs": []struct{}{}, "current": nil})
		return
	}

	runs, err := s.antiEntropyScrubber.ListRecentRuns(r.Context(), 10)
	if err != nil {
		s.writeError(w, "Failed to list scrub runs: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if runs == nil {
		runs = []cluster.ScrubRun{}
	}

	current := s.antiEntropyScrubber.CurrentCheckpoint()
	s.writeJSON(w, map[string]interface{}{
		"runs":    runs,
		"current": current,
	})
}

// handleDrainClusterNode starts the drain of a node, this one included (see
// DeadNodeReconciler.DrainNode).
func (s *Server) handleDrainClusterNode(w http.ResponseWriter, r *http.Request) {
	if currentUser := s.getAuthUser(r); currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}

	if !s.clusterManager.IsClusterEnabled() {
		s.writeError(w, "Cluster is not enabled", http.StatusBadRequest)
		return
	}
	if s.deadNodeReconciler == nil {
		s.writeError(w, "Dead-node reconciler is not running", http.StatusServiceUnavailable)
		return
	}

	vars := mux.Vars(r)
	nodeID := vars["nodeId"]
	if nodeID == "" {
		s.writeError(w, "Node ID is required", http.StatusBadRequest)
		return
	}

	var body struct {
		Reason string `json:"reason"`
	}
	// Body is optional — ignore decode errors when no body is supplied.
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Reason == "" {
		body.Reason = "manual drain"
	}

	if err := s.deadNodeReconciler.DrainNode(r.Context(), nodeID, body.Reason); err != nil {
		logrus.WithError(err).WithField("node_id", nodeID).Error("Drain failed")
		status := http.StatusInternalServerError
		if errors.Is(err, cluster.ErrBelowReplicationFactor) || errors.Is(err, cluster.ErrDrainBelowReplicationFactor) {
			status = http.StatusConflict
		}
		s.writeError(w, "Drain failed: "+err.Error(), status)
		return
	}
	s.syncMembershipNow()

	s.writeJSON(w, map[string]interface{}{
		"message": "Drain started: the node takes no new data and its objects are moved to the other nodes",
		"node_id": nodeID,
		"reason":  body.Reason,
	})
}

// handleGetClusterDegradedState returns the degraded reason of the nodes as
// they are now ("" when healthy). Used by the UI to render the degraded banner.
// GET /cluster/ha/degraded-state
func (s *Server) handleGetClusterDegradedState(w http.ResponseWriter, r *http.Request) {
	if currentUser := s.getAuthUser(r); currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}
	reason := s.deadNodeReconciler.DegradedReason(r.Context())
	s.writeJSON(w, map[string]interface{}{
		"degraded": reason != "",
		"reason":   reason,
	})
}

// handleSetClusterHA changes how the cluster keeps its data: a replication
// factor of whole copies, or parity.
func (s *Server) handleSetClusterHA(w http.ResponseWriter, r *http.Request) {
	if currentUser := s.getAuthUser(r); currentUser == nil || !s.isGlobalAdmin(currentUser) {
		s.writeError(w, "Access denied: global admin required", http.StatusForbidden)
		return
	}
	if !s.clusterManager.IsClusterEnabled() {
		s.writeError(w, "Cluster is not enabled", http.StatusBadRequest)
		return
	}
	var req struct {
		Factor int  `json:"factor"`
		Parity bool `json:"parity"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if !req.Parity && (req.Factor < 1 || req.Factor > 3) {
		s.writeError(w, "factor must be 1, 2, or 3", http.StatusBadRequest)
		return
	}
	nodes, err := s.healthyStandardNodes(r.Context())
	if err != nil {
		s.writeError(w, "Failed to retrieve cluster nodes: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := haNodesSuffice(nodes, req.Factor, req.Parity); err != nil {
		s.writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	previous, current, err := s.setProtection(r.Context(), req.Factor, req.Parity)
	if err != nil {
		s.writeError(w, "Failed to set replication factor: "+err.Error(), http.StatusInternalServerError)
		return
	}
	message := "Replication factor updated"
	if current.Parity {
		message = "Parity turned on"
	}
	s.writeJSON(w, map[string]interface{}{
		"message":         message,
		"previous_factor": previous.Factor,
		"previous_parity": previous.Parity,
		"new_factor":      current.Factor,
		"parity":          current.Parity,
	})
}

// healthyStandardNodes are the healthy nodes of the STANDARD class: those a
// protection places the data on.
func (s *Server) healthyStandardNodes(ctx context.Context) ([]*cluster.Node, error) {
	healthy, err := s.clusterManager.GetHealthyNodes(ctx)
	if err != nil {
		return nil, err
	}
	var nodes []*cluster.Node
	for _, n := range healthy {
		if s.clusterManager.NodeStorageClass(ctx, n) == storageclass.Standard {
			nodes = append(nodes, n)
		}
	}
	return nodes, nil
}

// haNodesSuffice checks a protection has the nodes it needs, three for parity
// and factor for copies, and that each has room for its share of the data
// held now, with a fifth more. The nodes without it are named.
func haNodesSuffice(nodes []*cluster.Node, factor int, parity bool) error {
	if parity && len(nodes) < 3 {
		return fmt.Errorf("Not enough healthy nodes: parity requires 3 healthy nodes, cluster has %d", len(nodes))
	}
	if !parity && len(nodes) < factor {
		return fmt.Errorf("Not enough healthy nodes: factor %d requires %d healthy node(s), cluster has %d", factor, factor, len(nodes))
	}
	var held int64
	for _, n := range nodes {
		held += n.CapacityUsed
	}
	// Copies: each node holds the data over the factor. Parity: each node a
	// shard of each write, Width/Data of the data over the nodes.
	var share int64
	if parity {
		if layout, ok := erasure.For(len(nodes)); ok {
			share = held * int64(layout.Width()) / int64(layout.Data) / int64(len(nodes))
		}
	} else {
		share = held / int64(factor)
	}
	need := int64(float64(share) * 1.2)
	var short []string
	for _, n := range nodes {
		if n.CapacityTotal-n.CapacityUsed < need {
			short = append(short, n.Name)
		}
	}
	if len(short) > 0 {
		return fmt.Errorf("Insufficient free space on %d node(s) (%s). Each node needs at least %d bytes free (current data × 1.2 headroom).",
			len(short), strings.Join(short, ", "), need)
	}
	return nil
}

// setProtection sets the cluster to parity or to a factor of copies, and has
// every node act on it when it changed. It gives the protection before and
// after.
func (s *Server) setProtection(ctx context.Context, factor int, parity bool) (cluster.Protection, cluster.Protection, error) {
	previous, _ := s.clusterManager.GetProtection(ctx)
	previousSettings := s.clusterManager.PlacementSettings(ctx)
	var err error
	if parity {
		err = s.clusterManager.SetParity(ctx, true)
	} else {
		err = s.clusterManager.SetReplicationFactor(ctx, factor)
		if err == nil && previous.Parity {
			err = s.clusterManager.SetParity(ctx, false)
		}
	}
	if err != nil {
		return previous, previous, err
	}
	current, _ := s.clusterManager.GetProtection(ctx)
	logrus.WithFields(logrus.Fields{
		"previous_factor": previous.Factor,
		"previous_parity": previous.Parity,
		"new_factor":      current.Factor,
		"new_parity":      current.Parity,
	}).Info("Cluster replication factor changed")
	if current != previous {
		s.protectionChanged(previousSettings, s.clusterManager.PlacementSettings(ctx))
		s.syncMembershipNow()
	}
	return previous, current, nil
}

// protectionChanged makes this node act on a change of how the cluster keeps
// its data (see Manager.PlacementSettings), made here or received from
// another node: its copies and shards follow the new protection. The work
// outlives the request that brings it.
func (s *Server) protectionChanged(previous, current string) {
	if s.haSyncWorker == nil || previous == current {
		return
	}
	s.haSyncWorker.Trigger(s.backgroundContext())
}
