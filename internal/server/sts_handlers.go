package server

// Console API handlers for STS temporary credentials. See docs/reference/api.md.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/sirupsen/logrus"
)

// startSTSSessionSweep deletes the sessions that expired over an hour ago.
// Validation rejects an expired session anyway; the hour keeps it visible in
// the console.
func (s *Server) startSTSSessionSweep(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Sweep once at startup rather than waiting a whole interval: a server that
	// was down for a while comes back with sessions that expired long ago.
	if removed, err := s.authManager.SweepExpiredSTSSessions(ctx); err == nil && removed > 0 {
		logrus.WithField("count", removed).Info("Swept expired STS sessions")
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runTask(ctx, "sts_session_sweep", func() error {
				removed, err := s.authManager.SweepExpiredSTSSessions(ctx)
				if err != nil {
					logrus.WithError(err).Warn("Failed to sweep expired STS sessions")
					return err
				}
				if removed > 0 {
					logrus.WithField("count", removed).Debug("Swept expired STS sessions")
				}
				return nil
			})
		}
	}
}

// handleReceiveSTSSessionSync applies a batch of temporary credentials pushed
// by a peer node: upsert every session, then delete the tombstoned ones.
// POST /api/internal/cluster/sts-session-sync
func (s *Server) handleReceiveSTSSessionSync(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sourceNodeID, ok := ctx.Value("cluster_node_id").(string)
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var payload cluster.STSSessionSyncPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	applied, err := s.storeSyncedSTSSessions(ctx, payload.Sessions)
	if err != nil {
		logrus.WithError(err).Warn("Synced STS sessions not stored: a revocation could not be checked")
		http.Error(w, "Failed to check for a revocation", http.StatusInternalServerError)
		return
	}
	revoked := 0
	for _, keyID := range payload.Deletions {
		// The revocation keeps the time it was made; one sent without it
		// keeps the time this node first recorded, or now.
		deletedAt := payload.DeletedAt[keyID]
		if deletedAt <= 0 {
			deletedAt = cluster.DeletionTime(ctx, s.db, cluster.EntityTypeSTSSession, keyID)
		}
		gone, err := s.applyReceivedDeletion(ctx, cluster.EntityTypeSTSSession, keyID, receivedDeletionTime(deletedAt), sourceNodeID)
		if err != nil {
			logrus.WithError(err).Warn("Failed to apply a revoked STS session")
			continue
		}
		if gone {
			revoked++
		}
	}

	logrus.WithFields(logrus.Fields{
		"source_node_id": sourceNodeID,
		"applied":        applied,
		"revoked":        revoked,
	}).Debug("STS session sync batch applied")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"applied": applied,
		"revoked": revoked,
	})
}

// storeSyncedSTSSessions stores the sessions a peer sends that are neither
// expired nor revoked here: a revoked one never comes back. A revocation that
// cannot be checked stops the batch, which the peer sends again.
func (s *Server) storeSyncedSTSSessions(ctx context.Context, sessions []*cluster.STSSessionData) (int, error) {
	now := time.Now().Unix()
	applied := 0
	for _, sess := range sessions {
		if sess.ExpiresAt <= now {
			continue
		}
		revoked, err := cluster.HasDeletion(ctx, s.db, cluster.EntityTypeSTSSession, sess.TempAccessKeyID)
		if err != nil {
			return applied, err
		}
		if revoked {
			continue
		}
		// A batch from a node that predates role sessions carries no mode: it
		// was a plain session there.
		_, err = s.db.ExecContext(ctx, `
			INSERT OR REPLACE INTO sts_sessions
			(temp_access_key_id, secret_access_key, session_token, user_id, session_policy,
			 role_arn, role_session_name, policy_mode, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, sess.TempAccessKeyID, sess.SecretAccessKey, sess.SessionToken,
			sess.UserID, nullableString(sess.SessionPolicy), nullableString(sess.RoleARN), nullableString(sess.RoleSessionName),
			cmp.Or(sess.PolicyMode, auth.STSPolicyModeRestrict), sess.CreatedAt, sess.ExpiresAt)
		if err != nil {
			logrus.WithError(err).WithField("temp_access_key_id", sess.TempAccessKeyID).
				Error("Failed to store synchronized STS session")
			continue
		}
		applied++
	}
	return applied, nil
}

// stsSessionResponse is the issuance payload. The secret and token are shown
// once, at issuance, and never returned by any listing.
type stsSessionResponse struct {
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
	SessionToken    string `json:"sessionToken"`
	ExpiresAt       int64  `json:"expiresAt"`
}

// stsSessionListItem is the scrubbed view used by listings. The session policy
// is not credential material, so it is returned as written — a caller needs to
// see how narrow a credential it issued.
type stsSessionListItem struct {
	AccessKeyID   string `json:"accessKeyId"`
	UserID        string `json:"userId"`
	Username      string `json:"username,omitempty"`
	SessionPolicy string `json:"sessionPolicy,omitempty"`
	CreatedAt     int64  `json:"createdAt"`
	ExpiresAt     int64  `json:"expiresAt"`
}

// handleIssueSTSSession issues temporary credentials for the requesting user.
// Sessions are always self-issued — no impersonation.
func (s *Server) handleIssueSTSSession(w http.ResponseWriter, r *http.Request) {
	currentUser := s.getAuthUser(r)
	if currentUser == nil {
		s.writeError(w, "Access denied", http.StatusForbidden)
		return
	}

	// Temporary credentials are S3 credentials; gate them on the same
	// capability that governs a user managing their own keys.
	if !s.isAdmin(currentUser) &&
		!auth.CheckCapabilityInContext(r.Context(), s.authManager, auth.CapKeysManageOwn) {
		s.writeError(w, "You do not have permission to manage API keys", http.StatusForbidden)
		return
	}

	duration, sessionPolicy, err := stsSessionRequest(r)
	if err != nil {
		s.writeError(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	session, err := s.authManager.IssueSTSSession(r.Context(), currentUser.ID, duration, sessionPolicy)
	if err != nil {
		message, status := stsIssueRefusal(err)
		s.writeError(w, message, status)
		return
	}

	// Push to all cluster nodes immediately so a client using the credential
	// right away doesn't hit a node that hasn't run its periodic sync yet.
	if s.stsSessionSyncMgr != nil {
		s.stsSessionSyncMgr.TriggerSync(r.Context())
	}

	s.writeJSON(w, stsSessionResponse{
		AccessKeyID:     session.TempAccessKeyID,
		SecretAccessKey: session.SecretAccessKey,
		SessionToken:    session.SessionToken,
		ExpiresAt:       session.ExpiresAt,
	})
}

// stsSessionRequest reads what a request for temporary credentials asks. An
// empty body asks the default duration; one that is not JSON is refused, not
// issued without the policy it meant to set. The policy travels either as a
// JSON object or as a JSON string holding the document — SDK users tend to
// send the second.
func stsSessionRequest(r *http.Request) (int, string, error) {
	var req struct {
		DurationSeconds int             `json:"durationSeconds"`
		SessionPolicy   json.RawMessage `json:"sessionPolicy,omitempty"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			return 0, "", err
		}
	}
	if len(req.SessionPolicy) == 0 {
		return req.DurationSeconds, "", nil
	}
	var asString string
	if json.Unmarshal(req.SessionPolicy, &asString) == nil {
		return req.DurationSeconds, asString, nil
	}
	return req.DurationSeconds, string(req.SessionPolicy), nil
}

// stsIssueRefusal is what a refused issuance answers, and with which status.
func stsIssueRefusal(err error) (string, int) {
	switch {
	case errors.Is(err, auth.ErrSTSInvalidPolicy):
		return err.Error(), http.StatusBadRequest
	case errors.Is(err, auth.ErrSTSInvalidDuration):
		return "Session duration must be between 15 minutes and the configured maximum", http.StatusBadRequest
	case errors.Is(err, auth.ErrSTSTooManySessions):
		return "Too many active sessions. Revoke unused sessions before issuing new ones.", http.StatusTooManyRequests
	case errors.Is(err, auth.ErrUserInactive):
		return "Access denied", http.StatusForbidden
	default:
		return err.Error(), http.StatusInternalServerError
	}
}

// handleListSTSSessions lists the caller's sessions; global admins may pass
// ?all=true to see every user's sessions.
func (s *Server) handleListSTSSessions(w http.ResponseWriter, r *http.Request) {
	currentUser := s.getAuthUser(r)
	if currentUser == nil {
		s.writeError(w, "Access denied", http.StatusForbidden)
		return
	}

	var (
		sessions []*auth.STSSession
		err      error
	)
	if r.URL.Query().Get("all") == "true" && s.isGlobalAdmin(currentUser) {
		sessions, err = s.authManager.ListAllSTSSessions(r.Context())
	} else {
		sessions, err = s.authManager.ListSTSSessions(r.Context(), currentUser.ID)
	}
	if err != nil {
		s.writeError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	items := make([]stsSessionListItem, 0, len(sessions))
	for _, sess := range sessions {
		item := stsSessionListItem{
			AccessKeyID:   sess.TempAccessKeyID,
			UserID:        sess.UserID,
			SessionPolicy: sess.SessionPolicy,
			CreatedAt:     sess.CreatedAt,
			ExpiresAt:     sess.ExpiresAt,
		}
		if user, uErr := s.authManager.GetUser(r.Context(), sess.UserID); uErr == nil && user != nil {
			item.Username = user.Username
		}
		items = append(items, item)
	}

	s.writeJSON(w, items)
}

// handleRevokeSTSSession deletes a session. Ownership is enforced in the auth
// manager: non-admins can only revoke their own.
func (s *Server) handleRevokeSTSSession(w http.ResponseWriter, r *http.Request) {
	currentUser := s.getAuthUser(r)
	if currentUser == nil {
		s.writeError(w, "Access denied", http.StatusForbidden)
		return
	}

	keyID := mux.Vars(r)["keyId"]
	err := s.authManager.RevokeSTSSession(r.Context(), keyID, currentUser.ID, s.isGlobalAdmin(currentUser))
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrSTSSessionNotFound):
			s.writeError(w, "Session not found", http.StatusNotFound)
		case errors.Is(err, auth.ErrAccessDenied):
			s.writeError(w, "Access denied", http.StatusForbidden)
		default:
			s.writeError(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	// Propagate the revocation immediately; the periodic sync is the fallback.
	if s.stsSessionSyncMgr != nil {
		s.stsSessionSyncMgr.TriggerSync(r.Context())
	}

	s.writeJSON(w, map[string]string{"message": "Session revoked"})
}

// handleReceiveConsoleSessionSync stores the console sessions a peer node
// sent: those made or renewed there, and those ended there.
// POST /api/internal/cluster/console-session-sync
func (s *Server) handleReceiveConsoleSessionSync(w http.ResponseWriter, r *http.Request) {
	if _, ok := r.Context().Value("cluster_node_id").(string); !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var payload cluster.ConsoleSessionSyncPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	sessions := make([]*auth.ConsoleSession, 0, len(payload.Sessions))
	for _, in := range payload.Sessions {
		sessions = append(sessions, &auth.ConsoleSession{
			ID: in.ID, UserID: in.UserID, Method: in.Method, ProviderID: in.ProviderID,
			IdPSubject: in.IdPSubject, IdPSession: in.IdPSession, IdPRefreshToken: in.IdPRefreshToken,
			CreatedAt: in.CreatedAt, RefreshedAt: in.RefreshedAt, ExpiresAt: in.ExpiresAt,
			RevokedAt: in.RevokedAt, RevokedReason: in.RevokedReason, UpdatedAt: in.UpdatedAt,
		})
	}
	if err := s.authManager.ApplyPeerSessions(r.Context(), sessions); err != nil {
		logrus.WithError(err).Error("Failed to store the console sessions a peer sent")
		http.Error(w, "Failed to store the sessions", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}
