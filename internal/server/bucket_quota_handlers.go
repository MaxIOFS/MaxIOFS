package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/sirupsen/logrus"
)

// bucketQuotaResponse is the JSON shape returned by the quota endpoints.
type bucketQuotaResponse struct {
	Quota *bucketQuotaPayload `json:"quota"`
	Usage bucketQuotaUsage    `json:"usage"`
}

type bucketQuotaPayload struct {
	MaxSizeBytes   int64 `json:"maxSizeBytes"`
	MaxObjectCount int64 `json:"maxObjectCount"`
}

type bucketQuotaUsage struct {
	TotalSize   int64 `json:"totalSize"`
	ObjectCount int64 `json:"objectCount"`
}

// authorizeBucketQuota is the tenant of the bucket a quota request names, when
// the caller may do action on it.
func (s *Server) authorizeBucketQuota(w http.ResponseWriter, r *http.Request, bucketName, action string) (string, bool) {
	if !s.requireConsoleBucketS3Action(w, r, bucketName, action, "You do not have permission to access this bucket's quota") {
		return "", false
	}
	user, _ := auth.GetUserFromContext(r.Context())
	return s.resolveConsoleBucketTenantID(r, bucketName, user), true
}

// writeBucketQuota answers a bucket's quota and its usage.
func (s *Server) writeBucketQuota(w http.ResponseWriter, r *http.Request, tenantID, bucketName string) {
	info, err := s.bucketManager.GetBucketInfo(r.Context(), tenantID, bucketName)
	if err != nil {
		s.writeRefusal(w, err)
		return
	}
	resp := bucketQuotaResponse{
		Usage: bucketQuotaUsage{TotalSize: info.TotalSize, ObjectCount: info.ObjectCount},
	}
	if info.Quota != nil {
		resp.Quota = &bucketQuotaPayload{
			MaxSizeBytes:   info.Quota.MaxSizeBytes,
			MaxObjectCount: info.Quota.MaxObjectCount,
		}
	}
	s.writeJSON(w, resp)
}

// handleGetBucketQuota returns the per-bucket storage quota and current usage.
// GET /api/v1/buckets/{bucket}/quota
func (s *Server) handleGetBucketQuota(w http.ResponseWriter, r *http.Request) {
	bucketName := mux.Vars(r)["bucket"]
	if tenantID, ok := s.authorizeBucketQuota(w, r, bucketName, auth.ActionGetBucketQuota); ok {
		s.writeBucketQuota(w, r, tenantID, bucketName)
	}
}

// handlePutBucketQuota sets or updates the per-bucket storage quota.
func (s *Server) handlePutBucketQuota(w http.ResponseWriter, r *http.Request) {
	bucketName := mux.Vars(r)["bucket"]
	tenantID, ok := s.authorizeBucketQuota(w, r, bucketName, auth.ActionPutBucketQuota)
	if !ok {
		return
	}
	var req bucketQuotaPayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}
	if req.MaxSizeBytes < 0 || req.MaxObjectCount < 0 {
		s.writeError(w, "Quota limits cannot be negative", http.StatusBadRequest)
		return
	}
	// No bucket of a tenant, whoever owns it, is given a size quota larger than
	// the space assigned to the tenant: the tenant quota is the hard ceiling.
	if err := s.withinTenantStorage(r.Context(), tenantID, req.MaxSizeBytes); err != nil {
		s.writeRefusal(w, err)
		return
	}

	// Both limits zero means "no quota": it is cleared, not stored as zeros.
	var quota *metadata.BucketQuota
	if req.MaxSizeBytes > 0 || req.MaxObjectCount > 0 {
		quota = &metadata.BucketQuota{
			MaxSizeBytes:   req.MaxSizeBytes,
			MaxObjectCount: req.MaxObjectCount,
		}
	}
	if err := s.bucketManager.SetQuota(r.Context(), tenantID, bucketName, quota); err != nil {
		s.writeRefusal(w, err)
		return
	}

	logrus.WithFields(logrus.Fields{
		"bucket":         bucketName,
		"tenant_id":      tenantID,
		"maxSizeBytes":   req.MaxSizeBytes,
		"maxObjectCount": req.MaxObjectCount,
		"cleared":        quota == nil,
	}).Info("Bucket storage quota updated")

	// The quota and the usage, for the console to show without asking again.
	s.writeBucketQuota(w, r, tenantID, bucketName)
}

// handleDeleteBucketQuota removes the per-bucket storage quota.
// DELETE /api/v1/buckets/{bucket}/quota
func (s *Server) handleDeleteBucketQuota(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	tenantID, ok := s.authorizeBucketQuota(w, r, bucketName, auth.ActionPutBucketQuota)
	if !ok {
		return
	}

	if err := s.bucketManager.DeleteQuota(ctx, tenantID, bucketName); err != nil {
		s.writeRefusal(w, err)
		return
	}

	logrus.WithFields(logrus.Fields{
		"bucket":    bucketName,
		"tenant_id": tenantID,
	}).Info("Bucket storage quota removed")

	s.writeJSON(w, map[string]interface{}{"success": true})
}

// withinTenantStorage refuses a bucket quota larger than the storage of the
// bucket's tenant: the tenant quota is the hard ceiling.
func (s *Server) withinTenantStorage(ctx context.Context, tenantID string, maxSizeBytes int64) error {
	if tenantID == "" || maxSizeBytes <= 0 {
		return nil
	}
	tenant, err := s.authManager.GetTenant(ctx, tenantID)
	if err != nil {
		return errors.New("Failed to retrieve tenant information")
	}
	if tenant.MaxStorageBytes > 0 && maxSizeBytes > tenant.MaxStorageBytes {
		return refused(http.StatusBadRequest, fmt.Sprintf(
			"Bucket quota (%d bytes) cannot exceed the tenant's storage quota (%d bytes)", maxSizeBytes, tenant.MaxStorageBytes))
	}
	return nil
}
