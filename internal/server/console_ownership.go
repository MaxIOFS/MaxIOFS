package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/acl"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
)

// consoleBucketTenant is the tenant of the bucket a console request names: the
// caller's, or the one a global administrator names.
func consoleBucketTenant(r *http.Request, user *auth.User) string {
	if tenantID := r.URL.Query().Get("tenantId"); tenantID != "" && auth.IsAdminUser(r.Context()) && user.TenantID == "" {
		return tenantID
	}
	return user.TenantID
}

// consoleBucket is the bucket a console request names, its tenant, and the
// user who asks, when that user may do action on it. One who may not is
// answered with denied.
func (s *Server) consoleBucket(w http.ResponseWriter, r *http.Request, action, denied string) (name, tenantID string, user *auth.User, ok bool) {
	name = mux.Vars(r)["bucket"]
	if !s.requireConsoleBucketS3Action(w, r, name, action, denied) {
		return "", "", nil, false
	}
	user, _ = auth.GetUserFromContext(r.Context())
	return name, consoleBucketTenant(r, user), user, true
}

// handleGetBucketOwnership gives the bucket's Object Ownership; "" for a bucket
// without one, whose ACLs are on.
func (s *Server) handleGetBucketOwnership(w http.ResponseWriter, r *http.Request) {
	bucketName, tenantID, _, ok := s.consoleBucket(w, r, auth.ActionGetBucketOwnership, "You do not have permission to read this bucket")
	if !ok {
		return
	}
	cfg, err := s.bucketManager.GetOwnershipControls(r.Context(), tenantID, bucketName)
	switch {
	case errors.Is(err, bucket.ErrBucketNotFound):
		s.writeError(w, "Bucket not found", http.StatusNotFound)
	case errors.Is(err, bucket.ErrOwnershipControlsNotFound):
		s.writeJSON(w, map[string]string{"objectOwnership": ""})
	case err != nil:
		s.writeError(w, err.Error(), http.StatusInternalServerError)
	default:
		s.writeJSON(w, map[string]string{"objectOwnership": cfg.ObjectOwnership})
	}
}

// handlePutBucketOwnership sets the bucket's Object Ownership. Turning ACLs off
// needs an ACL of the bucket that grants nothing to others, as in AWS.
func (s *Server) handlePutBucketOwnership(w http.ResponseWriter, r *http.Request) {
	bucketName, tenantID, _, ok := s.consoleBucket(w, r, auth.ActionPutBucketOwnership, "You do not have permission to configure this bucket")
	if !ok {
		return
	}

	var req struct {
		ObjectOwnership string `json:"objectOwnership"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !bucket.ValidObjectOwnership(req.ObjectOwnership) {
		s.writeError(w, "objectOwnership must be BucketOwnerEnforced, BucketOwnerPreferred or ObjectWriter", http.StatusBadRequest)
		return
	}
	if req.ObjectOwnership == bucket.ObjectOwnershipBucketOwnerEnforced {
		if err := s.bucketACLMayGoOff(r.Context(), tenantID, bucketName); err != nil {
			s.writeRefusal(w, err)
			return
		}
	}
	if err := s.bucketManager.SetOwnershipControls(r.Context(), tenantID, bucketName,
		&bucket.OwnershipControlsConfig{ObjectOwnership: req.ObjectOwnership}); err != nil {
		s.writeRefusal(w, err)
		return
	}

	s.writeJSON(w, map[string]interface{}{"success": true, "objectOwnership": req.ObjectOwnership})
}

// bucketACLMayGoOff refuses to turn a bucket's ACLs off while its ACL grants
// something to others, as AWS does, or cannot be read: it may.
func (s *Server) bucketACLMayGoOff(ctx context.Context, tenantID, bucketName string) error {
	stored, err := s.bucketManager.GetBucketACL(ctx, tenantID, bucketName)
	if err != nil && !errors.Is(err, bucket.ErrBucketNotFound) {
		return fmt.Errorf("The bucket's ACL could not be read: %w", err)
	}
	if current, ok := stored.(*acl.ACL); ok && !current.OwnerOnly() {
		return refused(http.StatusBadRequest, "The bucket's ACL grants access to others: make it private before turning ACLs off")
	}
	return nil
}
