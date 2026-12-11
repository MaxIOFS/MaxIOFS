package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/inventory"
	"github.com/sirupsen/logrus"
)

// handlePutBucketInventory configures inventory for a bucket
// PUT /api/v1/buckets/{bucket}/inventory
func (s *Server) handlePutBucketInventory(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	bucketName := mux.Vars(r)["bucket"]
	currentUser, ok := auth.GetUserFromContext(ctx)
	if !ok {
		s.writeError(w, "User not found in context", http.StatusUnauthorized)
		return
	}
	if !s.requireConsoleBucketS3Action(w, r, bucketName, auth.ActionPutBucketInventory,
		"You do not have permission to configure this bucket") {
		return
	}
	tenantID := consoleBucketTenant(r, currentUser)
	if _, err := s.bucketManager.GetBucketInfo(ctx, tenantID, bucketName); err != nil {
		s.writeError(w, "Bucket not found or access denied", http.StatusNotFound)
		return
	}

	var req inventoryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, fmt.Sprintf("Invalid request body: %v", err), http.StatusBadRequest)
		return
	}
	if msg := req.refusal(bucketName); msg != "" {
		s.writeError(w, msg, http.StatusBadRequest)
		return
	}
	if status, msg := s.inventoryDestinationRefusal(r, currentUser, tenantID, &req); status != 0 {
		s.writeError(w, msg, status)
		return
	}
	config, err := s.saveInventory(ctx, bucketName, tenantID, &req)
	if err != nil {
		s.writeError(w, fmt.Sprintf("Failed to save inventory configuration: %v", err), http.StatusInternalServerError)
		return
	}
	s.bucketManager.AuditSetting(ctx, "PutBucketInventoryConfiguration", tenantID, bucketName)
	s.writeJSON(w, config)
}

// inventoryRequest is an inventory as the console asks for it.
type inventoryRequest struct {
	Enabled           bool     `json:"enabled"`
	Frequency         string   `json:"frequency"` // "daily" or "weekly"
	Format            string   `json:"format"`    // "csv" or "json"
	DestinationBucket string   `json:"destination_bucket"`
	DestinationPrefix string   `json:"destination_prefix,omitempty"`
	IncludedFields    []string `json:"included_fields"`
	ScheduleTime      string   `json:"schedule_time"` // HH:MM format
}

// refusal is what keeps the request from being an inventory of bucketName,
// "" when nothing. It sets what the request leaves out: the default fields,
// at midnight.
func (req *inventoryRequest) refusal(bucketName string) string {
	if len(req.IncludedFields) == 0 {
		req.IncludedFields = inventory.DefaultIncludedFields()
	}
	if req.ScheduleTime == "" {
		req.ScheduleTime = "00:00"
	}
	_, badTime := time.Parse("15:04", req.ScheduleTime)
	switch {
	case req.Frequency != "daily" && req.Frequency != "weekly":
		return "Frequency must be 'daily' or 'weekly'"
	case req.Format != "csv" && req.Format != "json":
		return "Format must be 'csv' or 'json'"
	case req.Enabled && req.DestinationBucket == "":
		return "Destination bucket is required"
	case req.Enabled && req.DestinationBucket == bucketName:
		return "Circular reference: destination bucket cannot be the same as source bucket"
	case !inventory.ValidateIncludedFields(req.IncludedFields):
		return "Invalid included fields"
	case badTime != nil:
		return "schedule_time must be HH:MM"
	}
	return ""
}

// inventoryDestinationRefusal is why an enabled inventory may not write where
// it asks, with its status: a destination that is not there, or one the
// caller may not write to. 0 when nothing.
func (s *Server) inventoryDestinationRefusal(r *http.Request, user *auth.User, tenantID string, req *inventoryRequest) (int, string) {
	if !req.Enabled {
		return 0, ""
	}
	if _, err := s.bucketManager.GetBucketInfo(r.Context(), tenantID, req.DestinationBucket); err != nil {
		return http.StatusBadRequest, "Destination bucket not found or access denied"
	}
	if !s.userCanPerformConsoleS3Action(r, user, tenantID, auth.ActionPutObject,
		consoleObjectARN(req.DestinationBucket, req.DestinationPrefix)) {
		return http.StatusForbidden, "You do not have permission to write to the destination bucket"
	}
	return 0, ""
}

// applyTo gives config what the request sets.
func (req *inventoryRequest) applyTo(config *inventory.InventoryConfig) {
	config.Enabled = req.Enabled
	config.Frequency = req.Frequency
	config.Format = req.Format
	config.DestinationBucket = req.DestinationBucket
	config.DestinationPrefix = req.DestinationPrefix
	config.IncludedFields = req.IncludedFields
	config.ScheduleTime = req.ScheduleTime
}

// saveInventory keeps the inventory the request sets: the bucket's, changed,
// or a new one.
func (s *Server) saveInventory(ctx context.Context, bucketName, tenantID string, req *inventoryRequest) (*inventory.InventoryConfig, error) {
	if config, err := s.inventoryManager.GetConfig(ctx, bucketName, tenantID); err == nil {
		req.applyTo(config)
		return config, s.inventoryManager.UpdateConfig(ctx, config)
	}
	config := &inventory.InventoryConfig{BucketName: bucketName, TenantID: tenantID}
	req.applyTo(config)
	if err := s.inventoryManager.CreateConfig(ctx, config); err != nil {
		return nil, err
	}
	logrus.WithFields(logrus.Fields{
		"bucket":    bucketName,
		"tenant_id": tenantID,
		"frequency": req.Frequency,
	}).Info("Bucket inventory configuration created")
	return config, nil
}

// handleGetBucketInventory gets inventory configuration for a bucket
// GET /api/v1/buckets/{bucket}/inventory
func (s *Server) handleGetBucketInventory(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	if !s.requireConsoleBucketS3Action(w, r, bucketName, auth.ActionGetBucketInventory,
		"You do not have permission to read this bucket") {
		return
	}

	// Get current user
	currentUser, ok := auth.GetUserFromContext(ctx)
	if !ok {
		s.writeError(w, "User not found in context", http.StatusUnauthorized)
		return
	}

	tenantID := consoleBucketTenant(r, currentUser)

	// Verify bucket exists
	_, err := s.bucketManager.GetBucketInfo(ctx, tenantID, bucketName)
	if err != nil {
		s.writeError(w, "Bucket not found or access denied", http.StatusNotFound)
		return
	}

	// Get configuration
	config, err := s.inventoryManager.GetConfig(ctx, bucketName, tenantID)
	if err != nil {
		s.writeJSON(w, nil)
		return
	}

	s.writeJSON(w, config)
}

// handleDeleteBucketInventory deletes inventory configuration for a bucket
// DELETE /api/v1/buckets/{bucket}/inventory
func (s *Server) handleDeleteBucketInventory(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	// Get current user
	currentUser, ok := auth.GetUserFromContext(ctx)
	if !ok {
		s.writeError(w, "User not found in context", http.StatusUnauthorized)
		return
	}
	if !s.requireConsoleBucketS3Action(w, r, bucketName, auth.ActionPutBucketInventory,
		"You do not have permission to configure this bucket") {
		return
	}

	tenantID := consoleBucketTenant(r, currentUser)

	// Verify bucket exists
	_, err := s.bucketManager.GetBucketInfo(ctx, tenantID, bucketName)
	if err != nil {
		s.writeError(w, "Bucket not found or access denied", http.StatusNotFound)
		return
	}

	// Delete configuration
	err = s.inventoryManager.DeleteConfig(ctx, bucketName, tenantID)
	if errors.Is(err, inventory.ErrConfigNotFound) {
		s.writeError(w, "Inventory configuration not found", http.StatusNotFound)
		return
	}
	if err != nil {
		s.writeError(w, fmt.Sprintf("Failed to delete inventory configuration: %v", err), http.StatusInternalServerError)
		return
	}

	logrus.WithFields(logrus.Fields{
		"bucket":    bucketName,
		"tenant_id": tenantID,
	}).Info("Bucket inventory configuration deleted")
	s.bucketManager.AuditSetting(r.Context(), "DeleteBucketInventoryConfiguration", tenantID, bucketName)

	s.writeJSON(w, map[string]interface{}{
		"success": true,
		"message": "Inventory configuration deleted successfully",
	})
}

// handleListBucketInventoryReports lists inventory reports for a bucket
// GET /api/v1/buckets/{bucket}/inventory/reports
func (s *Server) handleListBucketInventoryReports(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	if !s.requireConsoleBucketS3Action(w, r, bucketName, auth.ActionGetBucketInventory,
		"You do not have permission to read this bucket") {
		return
	}

	// Get current user
	currentUser, ok := auth.GetUserFromContext(ctx)
	if !ok {
		s.writeError(w, "User not found in context", http.StatusUnauthorized)
		return
	}

	tenantID := consoleBucketTenant(r, currentUser)

	// Verify bucket exists
	_, err := s.bucketManager.GetBucketInfo(ctx, tenantID, bucketName)
	if err != nil {
		s.writeError(w, "Bucket not found or access denied", http.StatusNotFound)
		return
	}

	// Parse pagination parameters
	limitStr := r.URL.Query().Get("limit")
	offsetStr := r.URL.Query().Get("offset")

	limit := 50 // Default limit
	offset := 0 // Default offset

	if limitStr != "" {
		if parsedLimit, err := strconv.Atoi(limitStr); err == nil && parsedLimit > 0 {
			limit = parsedLimit
			if limit > 1000 {
				limit = 1000 // Max limit
			}
		}
	}

	if offsetStr != "" {
		if parsedOffset, err := strconv.Atoi(offsetStr); err == nil && parsedOffset >= 0 {
			offset = parsedOffset
		}
	}

	// List reports
	reports, err := s.inventoryManager.ListReports(ctx, bucketName, tenantID, limit, offset)
	if err != nil {
		s.writeError(w, fmt.Sprintf("Failed to list inventory reports: %v", err), http.StatusInternalServerError)
		return
	}

	s.writeJSON(w, map[string]interface{}{
		"reports": reports,
		"limit":   limit,
		"offset":  offset,
		"count":   len(reports),
	})
}
