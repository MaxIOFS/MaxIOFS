package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/kek"
	"github.com/sirupsen/logrus"
)

// handleReceiveKEKSync adopts cluster-shared encryption keys pushed by a peer
func (s *Server) handleReceiveKEKSync(w http.ResponseWriter, r *http.Request) {
	if s.kekStore == nil {
		http.Error(w, "encryption key store not available", http.StatusServiceUnavailable)
		return
	}

	var payload struct {
		Keys         []kek.KeyRecord `json:"keys"`
		SourceNodeID string          `json:"source_node_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.kekStore.AdoptClusterKeys(payload.Keys); err != nil {
		logrus.WithError(err).WithField("source_node_id", payload.SourceNodeID).
			Error("Failed to adopt synced encryption KEKs")
		// 409 only for a genuine key conflict (same version, different
		// material); malformed or otherwise invalid payloads are 400.
		status := http.StatusBadRequest
		if errors.Is(err, kek.ErrKeyConflict) {
			status = http.StatusConflict
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// encryptionAdminOnly refuses the encryption settings to anyone but a global
// administrator.
const encryptionAdminOnly = "Forbidden: only global admins can manage encryption recovery"

// requireGlobalAdmin resolves the requesting user and enforces global-admin
// access, refused with denied. Returns nil (after writing the error response)
// when access is denied.
func (s *Server) requireGlobalAdmin(w http.ResponseWriter, r *http.Request, denied string) *auth.User {
	user, exists := auth.GetUserFromContext(r.Context())
	if !exists {
		s.writeError(w, "Unauthorized", http.StatusUnauthorized)
		return nil
	}
	if !auth.IsAdminUser(r.Context()) || user.TenantID != "" {
		s.writeError(w, denied, http.StatusForbidden)
		return nil
	}
	return user
}

// handleEncryptionRecoveryStatus returns the KEK version and whether the
// recovery bundle has ever been downloaded.
// GET /api/v1/settings/encryption/recovery-status
func (s *Server) handleEncryptionRecoveryStatus(w http.ResponseWriter, r *http.Request) {
	if user := s.requireGlobalAdmin(w, r, encryptionAdminOnly); user == nil {
		return
	}
	if s.kekStore == nil {
		s.writeError(w, "Encryption key store is not available", http.StatusServiceUnavailable)
		return
	}

	_, kekVersion := s.kekStore.CurrentKEK()
	downloadedAt, err := s.bundleDownloadedAt(r.Context())
	if err != nil {
		logrus.WithError(err).Error("Failed to read recovery bundle download status")
		s.writeError(w, "Failed to read recovery status", http.StatusInternalServerError)
		return
	}

	resp := map[string]interface{}{
		"kekVersion":       kekVersion,
		"bundleDownloaded": downloadedAt > 0,
	}
	if downloadedAt > 0 {
		resp["downloadedAt"] = time.Unix(downloadedAt, 0).UTC().Format(time.RFC3339)
	}
	s.writeJSON(w, resp)
}

// recoveryBundleKey keeps, in a cluster, when the recovery bundle of the
// cluster's keys was last downloaded, through whichever node served it; 0
// after a rotation of the key.
const recoveryBundleKey = "encryption.recovery_bundle_downloaded_at"

// bundleDownloadedAt is when the recovery bundle was last downloaded: the
// cluster's in a cluster, this node's otherwise.
func (s *Server) bundleDownloadedAt(ctx context.Context) (int64, error) {
	if s.clusterManager == nil || !s.clusterManager.IsClusterEnabled() {
		return s.kekStore.BundleDownloadedAt()
	}
	value, err := cluster.GetGlobalConfig(ctx, s.db, recoveryBundleKey)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	at, _ := strconv.ParseInt(value, 10, 64)
	return at, nil
}

// noteRecoveryBundle records, in a cluster, when the recovery bundle was
// downloaded, or 0, and sends it to the other nodes.
func (s *Server) noteRecoveryBundle(ctx context.Context, at int64) {
	if s.clusterManager == nil || !s.clusterManager.IsClusterEnabled() {
		return
	}
	if err := cluster.SetGlobalConfig(ctx, s.db, recoveryBundleKey, strconv.FormatInt(at, 10)); err != nil {
		logrus.WithError(err).Warn("Failed to record the recovery bundle for the cluster")
		return
	}
	if s.globalConfigSyncMgr != nil {
		s.goWorker("send the recovery bundle state", func() { s.globalConfigSyncMgr.SyncNow(s.backgroundContext()) })
	}
}

// handleRotateKEK creates a new current KEK version.
func (s *Server) handleRotateKEK(w http.ResponseWriter, r *http.Request) {
	user := s.requireGlobalAdmin(w, r, encryptionAdminOnly)
	if user == nil {
		return
	}
	if s.kekStore == nil {
		s.writeError(w, "Encryption key store is not available", http.StatusServiceUnavailable)
		return
	}

	clusterEnabled := s.clusterManager != nil && s.clusterManager.IsClusterEnabled()
	newVersion, err := s.kekStore.Rotate(clusterEnabled)
	if err != nil {
		logrus.WithError(err).Error("KEK rotation failed")
		s.writeError(w, "Failed to rotate encryption key: "+err.Error(), http.StatusInternalServerError)
		return
	}
	logrus.WithFields(logrus.Fields{"user": user.Username, "kek_version": newVersion}).
		Info("Encryption KEK rotated by admin")
	s.auditChange(r, adminChange{event: audit.EventTypeEncryptionKeyRotated, resourceType: audit.ResourceTypeSystem,
		details: map[string]interface{}{"kek_version": newVersion}})

	syncCtx := s.serverCtx
	if syncCtx == nil {
		syncCtx = context.Background()
	}
	if clusterEnabled && s.globalConfigSyncMgr != nil {
		s.globalConfigSyncMgr.SyncKEKs(syncCtx)
	}
	// The bundle downloaded before lacks the new key, on every node.
	s.noteRecoveryBundle(r.Context(), 0)

	// Kick the worker so existing DEKs start re-wrapping immediately.
	bg := s.serverCtx
	if bg == nil {
		bg = context.Background()
	}
	s.startEncryptionPass(bg)

	s.writeJSON(w, map[string]interface{}{
		"newVersion": newVersion,
	})
}

// handleDownloadRecoveryBundle exports the KEK as a passphrase-encrypted
// bundle file and marks it as downloaded.
// POST /api/v1/settings/encryption/recovery-bundle  body: {"passphrase": "..."}
func (s *Server) handleDownloadRecoveryBundle(w http.ResponseWriter, r *http.Request) {
	user := s.requireGlobalAdmin(w, r, encryptionAdminOnly)
	if user == nil {
		return
	}
	if s.kekStore == nil {
		s.writeError(w, "Encryption key store is not available", http.StatusServiceUnavailable)
		return
	}

	var req struct {
		Passphrase string `json:"passphrase"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	if len(req.Passphrase) < kek.MinBundlePassphraseLen {
		s.writeError(w, fmt.Sprintf("Passphrase must be at least %d characters", kek.MinBundlePassphraseLen), http.StatusBadRequest)
		return
	}

	bundle, err := s.kekStore.ExportBundle(req.Passphrase)
	if err != nil {
		logrus.WithError(err).Error("Failed to export encryption recovery bundle")
		s.writeError(w, "Failed to export recovery bundle", http.StatusInternalServerError)
		return
	}

	if err := s.kekStore.MarkBundleDownloaded(); err != nil {
		// The download still proceeds — losing the tracking flag only means
		// the banner stays visible.
		logrus.WithError(err).Warn("Failed to record recovery bundle download")
	}
	s.noteRecoveryBundle(r.Context(), time.Now().Unix())

	logrus.WithField("user", user.Username).Info("Encryption recovery bundle downloaded")
	s.auditChange(r, adminChange{event: audit.EventTypeRecoveryBundleDownloaded, resourceType: audit.ResourceTypeSystem})

	filename := fmt.Sprintf("maxiofs-recovery-bundle-%s.json", time.Now().UTC().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(bundle)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(bundle)
}
