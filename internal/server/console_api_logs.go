package server

import (
	"encoding/json"
	"net/http"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/logging"
	"github.com/sirupsen/logrus"
)

// FrontendLogRequest represents a log entry from the frontend
type FrontendLogRequest struct {
	Level     string                 `json:"level"` // debug, info, warn, error
	Message   string                 `json:"message"`
	Context   map[string]interface{} `json:"context"`
	Timestamp string                 `json:"timestamp"`
	UserAgent string                 `json:"userAgent"`
	URL       string                 `json:"url"`
}

// handlePostFrontendLogs receives logs from the frontend
func (s *Server) handlePostFrontendLogs(w http.ResponseWriter, r *http.Request) {
	enabled, err := s.settingsManager.GetBool("logging.frontend_enabled")
	if err != nil {
		enabled = true // default to enabled
	}
	if !enabled {
		http.Error(w, "Frontend logging is disabled", http.StatusForbidden)
		return
	}
	var logReq FrontendLogRequest
	if err := json.NewDecoder(r.Body).Decode(&logReq); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	minLevel, err := s.settingsManager.Get("logging.frontend_level")
	if err != nil {
		minLevel = "error" // default
	}
	if !shouldLogLevel(logReq.Level, minLevel) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	logrus.WithFields(frontendLogFields(r, &logReq)).Log(frontendLevel(logReq.Level, logrus.InfoLevel), logReq.Message)
	w.WriteHeader(http.StatusNoContent)
}

// frontendLogFields are a frontend log's fields: the client's context, then
// what the server knows of the request. Who sent it is only ever the user
// signed in: the context never names one.
func frontendLogFields(r *http.Request, logReq *FrontendLogRequest) logrus.Fields {
	fields := logrus.Fields{}
	for k, v := range logReq.Context {
		fields[k] = v
	}
	delete(fields, "userId")
	delete(fields, "username")
	delete(fields, "tenantId")
	fields["component"] = "frontend"
	fields["url"] = logReq.URL
	fields["userAgent"] = logReq.UserAgent
	if user, exists := auth.GetUserFromContext(r.Context()); exists {
		fields["userId"] = user.ID
		fields["username"] = user.Username
		fields["tenantId"] = user.TenantID
	}
	return fields
}

// frontendLevels are the levels a frontend log names; "warning" is warn.
var frontendLevels = map[string]logrus.Level{
	"debug": logrus.DebugLevel, "info": logrus.InfoLevel, "warn": logrus.WarnLevel,
	"warning": logrus.WarnLevel, "error": logrus.ErrorLevel,
}

// frontendLevel is the level a name stands for, or the one given for a name
// it does not know.
func frontendLevel(name string, unknown logrus.Level) logrus.Level {
	if level, ok := frontendLevels[name]; ok {
		return level
	}
	return unknown
}

// shouldLogLevel checks if a log level should be logged based on minimum
// level: a log of no known level is info, a minimum of none known is error.
func shouldLogLevel(level, minLevel string) bool {
	return frontendLevel(level, logrus.InfoLevel) <= frontendLevel(minLevel, logrus.ErrorLevel)
}

// handleReconfigureLogging reconfigures logging based on current settings
func (s *Server) handleReconfigureLogging(w http.ResponseWriter, r *http.Request) {
	user := s.requireGlobalAdmin(w, r, "Forbidden")
	if user == nil {
		return
	}

	// Reconfigure logging
	s.loggingManager.Reconfigure()

	logrus.WithFields(logrus.Fields{
		"userId":   user.ID,
		"username": user.Username,
	}).Info("Logging reconfigured by admin")

	s.writeJSON(w, map[string]interface{}{
		"success": true,
		"message": "Logging reconfigured successfully",
	})
}

// ---- Logging Targets CRUD ----

// mask stands for a secret the console is not shown.
const mask = "••••••••"

// loggingAdmin checks the caller is a global administrator and the targets are
// available.
func (s *Server) loggingAdmin(w http.ResponseWriter, r *http.Request) (*auth.User, *logging.TargetStore, bool) {
	user, exists := auth.GetUserFromContext(r.Context())
	if !exists || user.TenantID != "" || !auth.IsAdminUser(r.Context()) {
		s.writeError(w, "Forbidden", http.StatusForbidden)
		return nil, nil, false
	}
	store := s.loggingManager.GetTargetStore()
	if store == nil {
		s.writeError(w, "Logging targets not available", http.StatusServiceUnavailable)
		return nil, nil, false
	}
	return user, store, true
}

// maskSecrets hides a target's secrets: a TLS key and an auth token stored
// are shown masked.
func maskSecrets(target *logging.TargetConfig) {
	if target.TLSKey != "" {
		target.TLSKey = mask
	}
	if target.AuthToken != "" {
		target.AuthToken = mask
	}
}

// targetRequest is a target config as the console sends it, and whether its
// stored TLS key is to be removed.
type targetRequest struct {
	logging.TargetConfig
	ClearTLSKey bool `json:"clear_tls_key"`
}

// withStoredSecrets gives a stored target's secrets back to a config the
// console sends for it: a TLS key left empty or masked, unless it is to be
// removed, and an auth token masked.
func withStoredSecrets(store *logging.TargetStore, req *targetRequest) {
	cfg := &req.TargetConfig
	if req.ClearTLSKey && cfg.TLSKey == mask {
		cfg.TLSKey = ""
	}
	keyKept := !req.ClearTLSKey && (cfg.TLSKey == "" || cfg.TLSKey == mask)
	tokenKept := cfg.AuthToken == mask
	if cfg.ID == "" || !keyKept && !tokenKept {
		return
	}
	stored, err := store.Get(cfg.ID)
	if err != nil {
		return
	}
	if keyKept {
		cfg.TLSKey = stored.TLSKey
	}
	if tokenKept {
		cfg.AuthToken = stored.AuthToken
	}
}

// decodeTarget reads a target config from the request.
func (s *Server) decodeTarget(w http.ResponseWriter, r *http.Request) (*targetRequest, bool) {
	var req targetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return nil, false
	}
	return &req, true
}

// handleListLoggingTargets returns all logging targets
func (s *Server) handleListLoggingTargets(w http.ResponseWriter, r *http.Request) {
	_, store, ok := s.loggingAdmin(w, r)
	if !ok {
		return
	}
	targets, err := store.List()
	if err != nil {
		s.writeError(w, "Failed to list logging targets: "+err.Error(), http.StatusInternalServerError)
		return
	}
	for i := range targets {
		maskSecrets(&targets[i])
	}
	s.writeJSON(w, map[string]interface{}{
		"targets":      targets,
		"active_count": s.loggingManager.GetActiveOutputs(),
	})
}

// handleGetLoggingTarget returns a logging target
func (s *Server) handleGetLoggingTarget(w http.ResponseWriter, r *http.Request) {
	_, store, ok := s.loggingAdmin(w, r)
	if !ok {
		return
	}
	target, err := store.Get(mux.Vars(r)["id"])
	if err != nil {
		s.writeError(w, "Logging target not found", http.StatusNotFound)
		return
	}
	maskSecrets(target)
	s.writeJSON(w, target)
}

// auditLoggingTarget records a change to a logging target, as a setting.
func (s *Server) auditLoggingTarget(r *http.Request, change, id, name string) {
	s.auditChange(r, adminChange{event: "setting_updated", resourceType: "setting", id: "logging.target." + id, name: name,
		details: map[string]interface{}{"logging_target": change}})
}

// handleCreateLoggingTarget creates a logging target
func (s *Server) handleCreateLoggingTarget(w http.ResponseWriter, r *http.Request) {
	user, store, ok := s.loggingAdmin(w, r)
	if !ok {
		return
	}
	req, ok := s.decodeTarget(w, r)
	if !ok {
		return
	}
	cfg := &req.TargetConfig
	if err := store.Create(cfg); err != nil {
		s.writeError(w, "Failed to create logging target: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.triggerSettingsSync(r.Context())
	s.loggingManager.Reconfigure()
	logrus.WithFields(logrus.Fields{
		"userId":      user.ID,
		"username":    user.Username,
		"target_id":   cfg.ID,
		"target_name": cfg.Name,
		"target_type": cfg.Type,
	}).Info("Logging target created by admin")
	s.auditLoggingTarget(r, "created", cfg.ID, cfg.Name)
	s.writeJSONWithStatus(w, http.StatusCreated, APIResponse{
		Success: true,
		Data: map[string]interface{}{
			"id":      cfg.ID,
			"name":    cfg.Name,
			"message": "Logging target created successfully",
		},
	})
}

// handleUpdateLoggingTarget changes a logging target; its secrets sent back
// masked or empty are kept.
func (s *Server) handleUpdateLoggingTarget(w http.ResponseWriter, r *http.Request) {
	user, store, ok := s.loggingAdmin(w, r)
	if !ok {
		return
	}
	req, ok := s.decodeTarget(w, r)
	if !ok {
		return
	}
	id := mux.Vars(r)["id"]
	req.ID = id
	withStoredSecrets(store, req)
	cfg := &req.TargetConfig
	if err := store.Update(cfg); err != nil {
		s.writeError(w, "Failed to update logging target: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.triggerSettingsSync(r.Context())
	s.loggingManager.Reconfigure()
	logrus.WithFields(logrus.Fields{
		"userId":      user.ID,
		"username":    user.Username,
		"target_id":   id,
		"target_name": cfg.Name,
	}).Info("Logging target updated by admin")
	s.auditLoggingTarget(r, "updated", id, cfg.Name)
	s.writeJSON(w, map[string]interface{}{
		"id":      id,
		"message": "Logging target updated successfully",
	})
}

// handleDeleteLoggingTarget removes a logging target
func (s *Server) handleDeleteLoggingTarget(w http.ResponseWriter, r *http.Request) {
	user, store, ok := s.loggingAdmin(w, r)
	if !ok {
		return
	}
	id := mux.Vars(r)["id"]
	name := id
	if target, err := store.Get(id); err == nil {
		name = target.Name
	}
	targetChanged := s.changedAt(r.Context(), cluster.EntityTypeLoggingTarget, id)
	if err := store.Delete(id); err != nil {
		s.writeError(w, "Failed to delete logging target: "+err.Error(), http.StatusNotFound)
		return
	}
	s.recordClusterDeletion(r.Context(), cluster.EntityTypeLoggingTarget, id, targetChanged, "logging target")
	s.loggingManager.Reconfigure()
	logrus.WithFields(logrus.Fields{
		"userId":    user.ID,
		"username":  user.Username,
		"target_id": id,
	}).Info("Logging target deleted by admin")
	s.auditLoggingTarget(r, "deleted", id, name)
	s.writeJSON(w, map[string]interface{}{
		"id":      id,
		"message": "Logging target deleted successfully",
	})
}

// handleTestLoggingTarget sends a test message through a stored target
func (s *Server) handleTestLoggingTarget(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.loggingAdmin(w, r); !ok {
		return
	}
	id := mux.Vars(r)["id"]
	if err := s.loggingManager.TestTarget(id); err != nil {
		logrus.WithError(err).WithField("target_id", id).Error("Failed to test logging target")
		s.writeError(w, "Test failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.writeJSON(w, map[string]interface{}{
		"success": true,
		"message": "Test message sent successfully",
	})
}

// handleTestLoggingTargetConfig sends a test message through a target config
// not saved: one the console edits takes the stored secrets it shows masked.
func (s *Server) handleTestLoggingTargetConfig(w http.ResponseWriter, r *http.Request) {
	_, store, ok := s.loggingAdmin(w, r)
	if !ok {
		return
	}
	req, ok := s.decodeTarget(w, r)
	if !ok {
		return
	}
	withStoredSecrets(store, req)
	cfg := &req.TargetConfig
	if err := s.loggingManager.TestTargetConfig(cfg); err != nil {
		logrus.WithError(err).WithField("target_type", cfg.Type).Error("Failed to test logging target config")
		s.writeError(w, "Test failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.writeJSON(w, map[string]interface{}{
		"success": true,
		"message": "Test message sent successfully",
	})
}
