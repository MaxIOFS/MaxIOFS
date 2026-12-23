package server

import (
	"context"
	"time"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/sirupsen/logrus"
)

// startPermissionExpiry removes the permissions on buckets that expired, every
// minute: the policy one is written as has no date.
func (s *Server) startPermissionExpiry(ctx context.Context) {
	s.goWorker("bucket permission expiry", func() {
		runEvery(ctx, 0, time.Minute, func() { s.dropExpiredBucketPermissions(ctx) })
	})
}

// dropExpiredBucketPermissions removes this node's permissions past their
// date, each with its policy. Every node removes its own, and the deletion of
// the policy is dated by the copy that expired: a permission renewed on
// another node, not here yet, stays.
func (s *Server) dropExpiredBucketPermissions(ctx context.Context) {
	mgr, ok := s.scopedBucketPermissionManager()
	if !ok {
		return
	}
	expired, err := s.expiredBucketPermissions(ctx)
	if err != nil {
		logrus.WithError(err).Warn("Expired bucket permissions could not be read")
		return
	}
	nodeID, _ := s.clusterManager.GetLocalNodeID(ctx)
	for _, p := range expired {
		target, targetID := auth.IAMTargetUser, p.UserID
		revoke := func() error {
			return mgr.RevokeBucketAccessScoped(ctx, p.BucketName, p.BucketTenantID, p.UserID, p.TenantID)
		}
		switch {
		case p.GroupID != "":
			target, targetID = auth.IAMTargetGroup, p.GroupID
			revoke = func() error { return mgr.RevokeGroupBucketAccessScoped(ctx, p.BucketName, p.BucketTenantID, p.GroupID) }
		case p.TenantID != "":
			target, targetID = auth.IAMTargetTenant, p.TenantID
		}
		log := logrus.WithFields(logrus.Fields{"bucket": p.BucketName, "target_type": target, "target_id": targetID})
		policy := cluster.IAMInlinePolicyID(target, targetID, "bucket-"+p.BucketName)
		written := s.changedAt(ctx, cluster.EntityTypeIAMInlinePolicy, policy)
		if err := revoke(); err != nil {
			log.WithError(err).Warn("Expired bucket permission not removed")
			continue
		}
		if written > 0 {
			if err := cluster.RecordDeletion(ctx, s.db, cluster.EntityTypeIAMInlinePolicy, policy, nodeID, written+1); err != nil {
				log.WithError(err).Warn("Failed to record the deletion of an expired permission's policy")
			}
		}
		log.Info("Expired bucket permission removed")
		s.logAuditEvent(ctx, &audit.AuditEvent{
			TenantID: p.BucketTenantID, UserID: "system", Username: "system",
			EventType: audit.EventTypePermissionsChanged, ResourceType: audit.ResourceTypeBucket, ResourceID: p.BucketName, ResourceName: p.BucketName,
			Action: audit.ActionUpdate, Status: audit.StatusSuccess,
			Details: map[string]interface{}{"expired": true, "user_id": p.UserID, "tenant_id": p.TenantID, "group_id": p.GroupID},
		})
	}
}

// expiredBucketPermissions are the permissions of this node past their date.
func (s *Server) expiredBucketPermissions(ctx context.Context) ([]auth.BucketPermission, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT bucket_name, bucket_tenant_id, COALESCE(user_id, ''), COALESCE(tenant_id, ''), COALESCE(group_id, '')
		FROM bucket_permissions
		WHERE expires_at > 0 AND expires_at <= ? AND COALESCE(user_id, tenant_id, group_id) IS NOT NULL`, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	var expired []auth.BucketPermission
	for rows.Next() {
		var p auth.BucketPermission
		if err := rows.Scan(&p.BucketName, &p.BucketTenantID, &p.UserID, &p.TenantID, &p.GroupID); err != nil {
			return nil, err
		}
		expired = append(expired, p)
	}
	return expired, rows.Err()
}
