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
	bucketName, tenantID, user, ok := s.consoleBucket(w, r, auth.ActionPutBucketReplication, "You do not have permission to manage replication for this bucket")
	if !ok {
		return
	}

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

// consoleReplicationRule is the rule a request names, and the user who asks,
// when that user may do action on the rule's bucket; nil, answered, otherwise.
func (s *Server) consoleReplicationRule(w http.ResponseWriter, r *http.Request, action, denied string) (*replication.ReplicationRule, *auth.User) {
	user, ok := auth.GetUserFromContext(r.Context())
	if !ok {
		s.writeError(w, "User not found in context", http.StatusUnauthorized)
		return nil, nil
	}
	rule, err := s.replicationManager.GetRule(r.Context(), mux.Vars(r)["ruleId"])
	switch {
	case err != nil:
		logrus.WithError(err).Error("Failed to get replication rule")
		s.writeError(w, "Failed to get replication rule", http.StatusInternalServerError)
	case rule == nil:
		s.writeError(w, "Replication rule not found", http.StatusNotFound)
	case !s.requireConsoleBucketS3Action(w, r, rule.SourceBucket, action, denied):
	case rule.TenantID != consoleBucketTenant(r, user):
		s.writeError(w, "Access denied", http.StatusForbidden)
	default:
		return rule, user
	}
	return nil, nil
}

func (s *Server) handleGetReplicationRule(w http.ResponseWriter, r *http.Request) {
	rule, _ := s.consoleReplicationRule(w, r, auth.ActionGetBucketReplication, "You do not have permission to read replication rules for this bucket")
	if rule == nil {
		return
	}

	response := replicationRuleResponseOf(rule)

	s.writeJSON(w, response)
}

func (s *Server) handleUpdateReplicationRule(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	existingRule, user := s.consoleReplicationRule(w, r, auth.ActionPutBucketReplication, "You do not have permission to manage replication for this bucket")
	if existingRule == nil {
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
		TenantID:     existingRule.TenantID,
		UserID:       user.ID,
		Username:     user.Username,
		EventType:    "replication.rule.updated",
		ResourceType: "replication_rule",
		ResourceID:   existingRule.ID,
		ResourceName: existingRule.SourceBucket,
		Action:       "update",
		Status:       "success",
		Details: map[string]interface{}{
			"rule_id": existingRule.ID,
			"enabled": req.Enabled,
		},
	})

	response := replicationRuleResponseOf(existingRule)

	s.writeJSON(w, response)
}

func (s *Server) handleDeleteReplicationRule(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	existingRule, user := s.consoleReplicationRule(w, r, auth.ActionPutBucketReplication, "You do not have permission to manage replication for this bucket")
	if existingRule == nil {
		return
	}

	if err := s.replicationManager.DeleteRule(ctx, existingRule.TenantID, existingRule.ID); err != nil {
		logrus.WithError(err).Error("Failed to delete replication rule")
		s.writeError(w, "Failed to delete replication rule", http.StatusInternalServerError)
		return
	}

	s.logAuditEvent(ctx, &audit.AuditEvent{
		TenantID:     existingRule.TenantID,
		UserID:       user.ID,
		Username:     user.Username,
		EventType:    "replication.rule.deleted",
		ResourceType: "replication_rule",
		ResourceID:   existingRule.ID,
		ResourceName: existingRule.SourceBucket,
		Action:       "delete",
		Status:       "success",
		Details: map[string]interface{}{
			"rule_id": existingRule.ID,
		},
	})

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGetReplicationMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rule, _ := s.consoleReplicationRule(w, r, auth.ActionGetBucketReplication, "You do not have permission to read replication rules for this bucket")
	if rule == nil {
		return
	}

	metrics, err := s.replicationManager.GetMetrics(ctx, rule.ID)
	if err != nil {
		logrus.WithError(err).Error("Failed to get replication metrics")
		s.writeError(w, "Failed to get replication metrics", http.StatusInternalServerError)
		return
	}

	s.writeJSON(w, metrics)
}

// handleTriggerReplicationSync triggers a manual replication sync for a rule
func (s *Server) handleTriggerReplicationSync(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rule, _ := s.consoleReplicationRule(w, r, auth.ActionPutBucketReplication, "You do not have permission to manage replication for this bucket")
	if rule == nil {
		return
	}

	// Trigger manual sync
	queuedCount, err := s.replicationManager.SyncRule(ctx, rule.ID)
	if err != nil {
		logrus.WithError(err).Error("Failed to trigger replication sync")
		s.writeError(w, fmt.Sprintf("Failed to trigger sync: %v", err), http.StatusInternalServerError)
		return
	}

	logrus.WithFields(logrus.Fields{
		"rule_id":      rule.ID,
		"tenant_id":    rule.TenantID,
		"queued_count": queuedCount,
	}).Info("Manual replication sync triggered")

	response := map[string]interface{}{
		"success":      true,
		"message":      "Replication sync triggered successfully",
		"queued_count": queuedCount,
		"rule_id":      rule.ID,
	}

	s.writeJSON(w, response)
}
