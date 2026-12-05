package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/replication"
	"github.com/sirupsen/logrus"
)

// ReplicationRuleRequest represents the request body for creating/updating a replication rule
type ReplicationRuleRequest struct {
	DestinationEndpoint  string                         `json:"destination_endpoint"`
	DestinationBucket    string                         `json:"destination_bucket"`
	DestinationAccessKey string                         `json:"destination_access_key"`
	DestinationSecretKey string                         `json:"destination_secret_key"`
	DestinationRegion    string                         `json:"destination_region,omitempty"`
	Prefix               string                         `json:"prefix,omitempty"`
	Enabled              bool                           `json:"enabled"`
	Priority             int                            `json:"priority"`
	Mode                 replication.ReplicationMode    `json:"mode"`
	ScheduleInterval     int                            `json:"schedule_interval,omitempty"`
	ConflictResolution   replication.ConflictResolution `json:"conflict_resolution"`
	ReplicateDeletes     bool                           `json:"replicate_deletes"`
	ReplicateMetadata    bool                           `json:"replicate_metadata"`
}

// ReplicationRuleResponse represents the response for a replication rule
type ReplicationRuleResponse struct {
	ID                   string                         `json:"id"`
	TenantID             string                         `json:"tenant_id"`
	SourceBucket         string                         `json:"source_bucket"`
	DestinationEndpoint  string                         `json:"destination_endpoint"`
	DestinationBucket    string                         `json:"destination_bucket"`
	DestinationAccessKey string                         `json:"destination_access_key"`
	DestinationRegion    string                         `json:"destination_region,omitempty"`
	Prefix               string                         `json:"prefix,omitempty"`
	Enabled              bool                           `json:"enabled"`
	Priority             int                            `json:"priority"`
	Mode                 replication.ReplicationMode    `json:"mode"`
	ScheduleInterval     int                            `json:"schedule_interval,omitempty"`
	ConflictResolution   replication.ConflictResolution `json:"conflict_resolution"`
	ReplicateDeletes     bool                           `json:"replicate_deletes"`
	ReplicateMetadata    bool                           `json:"replicate_metadata"`
	CreatedAt            string                         `json:"created_at"`
	UpdatedAt            string                         `json:"updated_at"`
}

// replicationRuleResponseOf is a rule as the console is answered it: never
// its destination secret.
func replicationRuleResponseOf(rule *replication.ReplicationRule) ReplicationRuleResponse {
	return ReplicationRuleResponse{
		ID:                   rule.ID,
		TenantID:             rule.TenantID,
		SourceBucket:         rule.SourceBucket,
		DestinationEndpoint:  rule.DestinationEndpoint,
		DestinationBucket:    rule.DestinationBucket,
		DestinationAccessKey: rule.DestinationAccessKey,
		DestinationRegion:    rule.DestinationRegion,
		Prefix:               rule.Prefix,
		Enabled:              rule.Enabled,
		Priority:             rule.Priority,
		Mode:                 rule.Mode,
		ScheduleInterval:     rule.ScheduleInterval,
		ConflictResolution:   rule.ConflictResolution,
		ReplicateDeletes:     rule.ReplicateDeletes,
		ReplicateMetadata:    rule.ReplicateMetadata,
		CreatedAt:            rule.CreatedAt.Format(time.RFC3339),
		UpdatedAt:            rule.UpdatedAt.Format(time.RFC3339),
	}
}

// refusal is what keeps the request from being a rule, "" when nothing: a
// destination, its access key, and its secret unless the rule has one stored.
func (req *ReplicationRuleRequest) refusal(secretStored bool) string {
	switch {
	case req.DestinationEndpoint == "" || req.DestinationBucket == "":
		return "destination_endpoint and destination_bucket are required"
	case req.DestinationAccessKey == "" || req.DestinationSecretKey == "" && !secretStored:
		return "destination_access_key and destination_secret_key are required"
	}
	return ""
}

// applyTo gives rule what the request sets. A secret not sent is the one the
// rule has: the console is never shown it, and sends none to keep it.
func (req *ReplicationRuleRequest) applyTo(rule *replication.ReplicationRule) {
	rule.DestinationEndpoint = req.DestinationEndpoint
	rule.DestinationBucket = req.DestinationBucket
	rule.DestinationAccessKey = req.DestinationAccessKey
	if req.DestinationSecretKey != "" {
		rule.DestinationSecretKey = req.DestinationSecretKey
	}
	rule.DestinationRegion = req.DestinationRegion
	rule.Prefix = req.Prefix
	rule.Enabled = req.Enabled
	rule.Priority = req.Priority
	rule.Mode = req.Mode
	rule.ScheduleInterval = req.ScheduleInterval
	rule.ConflictResolution = req.ConflictResolution
	rule.ReplicateDeletes = req.ReplicateDeletes
	rule.ReplicateMetadata = req.ReplicateMetadata
}

// ReplicationMetricsResponse represents the response for replication metrics
type ReplicationMetricsResponse struct {
	RuleID           string  `json:"rule_id"`
	TotalObjects     int64   `json:"total_objects"`
	PendingObjects   int64   `json:"pending_objects"`
	CompletedObjects int64   `json:"completed_objects"`
	FailedObjects    int64   `json:"failed_objects"`
	BytesReplicated  int64   `json:"bytes_replicated"`
	LastSuccess      *string `json:"last_success,omitempty"`
	LastFailure      *string `json:"last_failure,omitempty"`
}

// writeRuleError answers a rule the manager refused with the reason, and any
// other failure as the server's.
func (s *Server) writeRuleError(w http.ResponseWriter, err error, failure string) {
	logrus.WithError(err).Error(failure)
	if errors.Is(err, replication.ErrInvalidEndpoint) {
		s.writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.writeError(w, failure, http.StatusInternalServerError)
}

func (s *Server) handleCreateReplicationRule(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	user, userExists := auth.GetUserFromContext(ctx)
	if !userExists {
		s.writeError(w, "User not found in context", http.StatusUnauthorized)
		return
	}

	if !s.requireConsoleBucketS3Action(w, r, bucketName, auth.ActionPutBucketReplication,
		"You do not have permission to manage replication for this bucket") {
		return
	}

	tenantID := consoleBucketTenant(r, user)

	// Check if bucket exists
	_, err := s.bucketManager.GetBucketInfo(ctx, tenantID, bucketName)
	if err != nil {
		s.writeError(w, "Bucket not found", http.StatusNotFound)
		return
	}

	var req ReplicationRuleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if msg := req.refusal(false); msg != "" {
		s.writeError(w, msg, http.StatusBadRequest)
		return
	}
	rule := &replication.ReplicationRule{TenantID: tenantID, SourceBucket: bucketName}
	req.applyTo(rule)

	if err := s.replicationManager.CreateRule(ctx, rule); err != nil {
		s.writeRuleError(w, err, "Failed to create replication rule")
		return
	}

	s.logAuditEvent(ctx, &audit.AuditEvent{
		TenantID:     tenantID,
		UserID:       user.ID,
		Username:     user.Username,
		EventType:    "replication.rule.created",
		ResourceType: "replication_rule",
		ResourceID:   rule.ID,
		ResourceName: bucketName,
		Action:       "create",
		Status:       "success",
		Details: map[string]interface{}{
			"rule_id":       rule.ID,
			"source_bucket": bucketName,
			"dest_bucket":   req.DestinationBucket,
		},
	})

	response := replicationRuleResponseOf(rule)

	s.writeCreated(w, response)
}

func (s *Server) handleListReplicationRules(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	user, userExists := auth.GetUserFromContext(ctx)
	if !userExists {
		s.writeError(w, "User not found in context", http.StatusUnauthorized)
		return
	}

	// Reading a rule returns its destination credentials, so it is guarded
	// rather than open to any session.
	if !s.requireConsoleBucketS3Action(w, r, bucketName, auth.ActionGetBucketReplication,
		"You do not have permission to read replication rules for this bucket") {
		return
	}

	tenantID := consoleBucketTenant(r, user)

	rules, err := s.replicationManager.ListRules(ctx, tenantID)
	if err != nil {
		logrus.WithError(err).Error("Failed to list replication rules")
		s.writeError(w, "Failed to list replication rules", http.StatusInternalServerError)
		return
	}

	var bucketRules []ReplicationRuleResponse
	for _, rule := range rules {
		if rule.SourceBucket == bucketName {
			bucketRules = append(bucketRules, replicationRuleResponseOf(rule))
		}
	}

	s.writeJSON(w, map[string]interface{}{
		"rules": bucketRules,
	})
}

func (s *Server) handleGetReplicationRule(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	vars := mux.Vars(r)
	ruleID := vars["ruleId"]

	user, userExists := auth.GetUserFromContext(ctx)
	if !userExists {
		s.writeError(w, "User not found in context", http.StatusUnauthorized)
		return
	}

	tenantID := consoleBucketTenant(r, user)

	rule, err := s.replicationManager.GetRule(ctx, ruleID)
	if err != nil {
		logrus.WithError(err).Error("Failed to get replication rule")
		s.writeError(w, "Failed to get replication rule", http.StatusInternalServerError)
		return
	}

	if rule == nil {
		s.writeError(w, "Replication rule not found", http.StatusNotFound)
		return
	}

	if !s.requireConsoleBucketS3Action(w, r, rule.SourceBucket, auth.ActionGetBucketReplication,
		"You do not have permission to read replication rules for this bucket") {
		return
	}

	if rule.TenantID != tenantID {
		s.writeError(w, "Access denied", http.StatusForbidden)
		return
	}

	response := replicationRuleResponseOf(rule)

	s.writeJSON(w, response)
}

func (s *Server) handleUpdateReplicationRule(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	vars := mux.Vars(r)
	ruleID := vars["ruleId"]

	user, userExists := auth.GetUserFromContext(ctx)
	if !userExists {
		s.writeError(w, "User not found in context", http.StatusUnauthorized)
		return
	}

	tenantID := consoleBucketTenant(r, user)

	existingRule, err := s.replicationManager.GetRule(ctx, ruleID)
	if err != nil {
		logrus.WithError(err).Error("Failed to get replication rule")
		s.writeError(w, "Failed to get replication rule", http.StatusInternalServerError)
		return
	}

	if existingRule == nil {
		s.writeError(w, "Replication rule not found", http.StatusNotFound)
		return
	}

	if !s.requireConsoleBucketS3Action(w, r, existingRule.SourceBucket, auth.ActionPutBucketReplication,
		"You do not have permission to manage replication for this bucket") {
		return
	}

	if existingRule.TenantID != tenantID {
		s.writeError(w, "Access denied", http.StatusForbidden)
		return
	}

	var req ReplicationRuleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if msg := req.refusal(existingRule.DestinationSecretKey != ""); msg != "" {
		s.writeError(w, msg, http.StatusBadRequest)
		return
	}
	req.applyTo(existingRule)

	if err := s.replicationManager.UpdateRule(ctx, existingRule); err != nil {
		s.writeRuleError(w, err, "Failed to update replication rule")
		return
	}

	s.logAuditEvent(ctx, &audit.AuditEvent{
		TenantID:     tenantID,
		UserID:       user.ID,
		Username:     user.Username,
		EventType:    "replication.rule.updated",
		ResourceType: "replication_rule",
		ResourceID:   ruleID,
		ResourceName: existingRule.SourceBucket,
		Action:       "update",
		Status:       "success",
		Details: map[string]interface{}{
			"rule_id": ruleID,
			"enabled": req.Enabled,
		},
	})

	response := replicationRuleResponseOf(existingRule)

	s.writeJSON(w, response)
}

func (s *Server) handleDeleteReplicationRule(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	vars := mux.Vars(r)
	ruleID := vars["ruleId"]

	user, userExists := auth.GetUserFromContext(ctx)
	if !userExists {
		s.writeError(w, "User not found in context", http.StatusUnauthorized)
		return
	}

	tenantID := consoleBucketTenant(r, user)

	existingRule, err := s.replicationManager.GetRule(ctx, ruleID)
	if err != nil {
		logrus.WithError(err).Error("Failed to get replication rule")
		s.writeError(w, "Failed to get replication rule", http.StatusInternalServerError)
		return
	}

	if existingRule == nil {
		s.writeError(w, "Replication rule not found", http.StatusNotFound)
		return
	}

	if !s.requireConsoleBucketS3Action(w, r, existingRule.SourceBucket, auth.ActionPutBucketReplication,
		"You do not have permission to manage replication for this bucket") {
		return
	}

	if existingRule.TenantID != tenantID {
		s.writeError(w, "Access denied", http.StatusForbidden)
		return
	}

	if err := s.replicationManager.DeleteRule(ctx, tenantID, ruleID); err != nil {
		logrus.WithError(err).Error("Failed to delete replication rule")
		s.writeError(w, "Failed to delete replication rule", http.StatusInternalServerError)
		return
	}

	s.logAuditEvent(ctx, &audit.AuditEvent{
		TenantID:     tenantID,
		UserID:       user.ID,
		Username:     user.Username,
		EventType:    "replication.rule.deleted",
		ResourceType: "replication_rule",
		ResourceID:   ruleID,
		ResourceName: existingRule.SourceBucket,
		Action:       "delete",
		Status:       "success",
		Details: map[string]interface{}{
			"rule_id": ruleID,
		},
	})

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGetReplicationMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	vars := mux.Vars(r)
	ruleID := vars["ruleId"]

	user, userExists := auth.GetUserFromContext(ctx)
	if !userExists {
		s.writeError(w, "User not found in context", http.StatusUnauthorized)
		return
	}

	tenantID := consoleBucketTenant(r, user)

	rule, err := s.replicationManager.GetRule(ctx, ruleID)
	if err != nil {
		logrus.WithError(err).Error("Failed to get replication rule")
		s.writeError(w, "Failed to get replication rule", http.StatusInternalServerError)
		return
	}

	if rule == nil {
		s.writeError(w, "Replication rule not found", http.StatusNotFound)
		return
	}

	if !s.requireConsoleBucketS3Action(w, r, rule.SourceBucket, auth.ActionGetBucketReplication,
		"You do not have permission to read replication rules for this bucket") {
		return
	}

	if rule.TenantID != tenantID {
		s.writeError(w, "Access denied", http.StatusForbidden)
		return
	}

	metrics, err := s.replicationManager.GetMetrics(ctx, ruleID)
	if err != nil {
		logrus.WithError(err).Error("Failed to get replication metrics")
		s.writeError(w, "Failed to get replication metrics", http.StatusInternalServerError)
		return
	}

	response := ReplicationMetricsResponse{
		RuleID:           metrics.RuleID,
		TotalObjects:     metrics.TotalObjects,
		PendingObjects:   metrics.PendingObjects,
		CompletedObjects: metrics.CompletedObjects,
		FailedObjects:    metrics.FailedObjects,
		BytesReplicated:  metrics.BytesReplicated,
	}

	if metrics.LastSuccess != nil {
		lastSuccess := metrics.LastSuccess.Format("2006-01-02T15:04:05Z07:00")
		response.LastSuccess = &lastSuccess
	}

	if metrics.LastFailure != nil {
		lastFailure := metrics.LastFailure.Format("2006-01-02T15:04:05Z07:00")
		response.LastFailure = &lastFailure
	}

	s.writeJSON(w, response)
}

// handleTriggerReplicationSync triggers a manual replication sync for a rule
func (s *Server) handleTriggerReplicationSync(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	vars := mux.Vars(r)
	ruleID := vars["ruleId"]

	user, userExists := auth.GetUserFromContext(ctx)
	if !userExists {
		s.writeError(w, "User not found in context", http.StatusUnauthorized)
		return
	}

	tenantID := consoleBucketTenant(r, user)

	// Get rule to verify tenant ownership
	rule, err := s.replicationManager.GetRule(ctx, ruleID)
	if err != nil {
		logrus.WithError(err).Error("Failed to get replication rule")
		s.writeError(w, "Failed to get replication rule", http.StatusInternalServerError)
		return
	}

	if rule == nil {
		s.writeError(w, "Replication rule not found", http.StatusNotFound)
		return
	}

	if !s.requireConsoleBucketS3Action(w, r, rule.SourceBucket, auth.ActionPutBucketReplication,
		"You do not have permission to manage replication for this bucket") {
		return
	}

	if rule.TenantID != tenantID {
		s.writeError(w, "Access denied", http.StatusForbidden)
		return
	}

	// Trigger manual sync
	queuedCount, err := s.replicationManager.SyncRule(ctx, ruleID)
	if err != nil {
		logrus.WithError(err).Error("Failed to trigger replication sync")
		s.writeError(w, fmt.Sprintf("Failed to trigger sync: %v", err), http.StatusInternalServerError)
		return
	}

	logrus.WithFields(logrus.Fields{
		"rule_id":      ruleID,
		"tenant_id":    tenantID,
		"queued_count": queuedCount,
	}).Info("Manual replication sync triggered")

	response := map[string]interface{}{
		"success":      true,
		"message":      "Replication sync triggered successfully",
		"queued_count": queuedCount,
		"rule_id":      ruleID,
	}

	s.writeJSON(w, response)
}
