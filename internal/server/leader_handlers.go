package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/sirupsen/logrus"
)

// handleLeaderLease answers a candidate asking for this node's vote.
// POST /api/internal/cluster/leader-lease
func (s *Server) handleLeaderLease(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if _, ok := ctx.Value("cluster_node_id").(string); !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if s.leaderMgr == nil {
		http.Error(w, "Leader election not available", http.StatusServiceUnavailable)
		return
	}

	var req cluster.LeaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	if req.CandidateID == "" || req.Term <= 0 {
		http.Error(w, "A candidate and a term are required", http.StatusBadRequest)
		return
	}

	answer := s.leaderMgr.GrantLease(ctx, &req)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

// requireCoordinator lets a configuration write proceed on this node, or
// forwards it to the coordinator, so any node takes the write. It reports
// whether the caller serves the request here.
func (s *Server) requireCoordinator(w http.ResponseWriter, r *http.Request) bool {
	// Without a cluster there is nobody to disagree with.
	if s.leaderMgr == nil || s.clusterManager == nil || !s.clusterManager.IsClusterEnabled() {
		return true
	}
	if s.leaderMgr.IsLeader() {
		return true
	}

	if r.Header.Get(forwardedHeader) == "true" {
		w.Header().Set("Retry-After", "5")
		s.writeError(w,
			"The cluster coordinator changed while this request was in flight. Try again.",
			http.StatusServiceUnavailable)
		return false
	}

	logrus.WithFields(logrus.Fields{
		"path":   r.URL.Path,
		"method": r.Method,
	}).Debug("Forwarding a configuration change to the coordinator")

	s.forwardToCoordinator(w, r)
	return false
}

// coordinatorMiddleware gates the console's configuration writes.
func (s *Server) coordinatorMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}

		if coordinatorExemptPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		if !s.requireCoordinator(w, r) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// signInPaths are the console paths of a sign-in. Any node serves them: an
// election takes seconds, and an operator locked out of the console during it
// cannot see what caused it. Each node counts its own failed sign-ins.
var signInPaths = map[string]bool{
	"/auth/login":       true,
	"/auth/logout":      true,
	"/auth/refresh":     true,
	"/auth/2fa/verify":  true,
	"/auth/oauth/start": true,
}

// coordinatorExemptPath reports whether a mutating request is not a
// configuration change, and so may be served by any node.
func coordinatorExemptPath(path string) bool {
	// Node-to-node traffic carries its own coordination, and gating it would
	// stop the cluster from healing itself.
	if strings.HasPrefix(path, "/api/internal/") {
		return true
	}
	if signInPaths[consoleRelPath(path)] {
		return true
	}
	// A join, and its join code, are the business of the node being added.
	switch consoleRelPath(path) {
	case "/cluster/join", "/cluster/join-code":
		return true
	}

	// A bucket's own state is on every node, which sends its changes to the
	// others, and needs no arbitration.
	return bucketScopedPath(path)
}

// bucketScopedPath reports whether a console path addresses a bucket's own
// state: anything under /buckets/{bucket} except its permissions, which are
// cluster configuration.
func bucketScopedPath(path string) bool {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if part != "buckets" {
			continue
		}
		if i+1 >= len(parts) || parts[i+1] == "" {
			return false
		}
		return i+2 >= len(parts) || parts[i+2] != "permissions"
	}
	return false
}
