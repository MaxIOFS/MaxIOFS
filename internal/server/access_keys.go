package server

import (
	"context"
	"fmt"
	"net/http"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/sirupsen/logrus"
)

// accessKeyQuotaError is the error of a key its owner's tenant has no room for.
type accessKeyQuotaError struct{ current, max int64 }

func (e *accessKeyQuotaError) Error() string {
	return fmt.Sprintf("Tenant access keys quota exceeded (%d/%d). Cannot create more access keys.", e.current, e.max)
}

// createAccessKey makes a key of owner within its tenant's quota, sends it to
// the other nodes and audits it as made by actor. The console and the IAM API
// make keys here.
func (s *Server) createAccessKey(r *http.Request, actor, owner *auth.User) (*auth.AccessKey, error) {
	ctx := r.Context()
	if owner.TenantID != "" {
		tenant, err := s.authManager.GetTenant(ctx, owner.TenantID)
		if err != nil {
			return nil, fmt.Errorf("failed to retrieve tenant information: %w", err)
		}
		if tenant.CurrentAccessKeys >= tenant.MaxAccessKeys {
			return nil, &accessKeyQuotaError{tenant.CurrentAccessKeys, tenant.MaxAccessKeys}
		}
	}
	key, err := s.authManager.GenerateAccessKey(ctx, owner.ID)
	if err != nil {
		return nil, err
	}
	s.sendAccessKeys(ctx)
	s.auditAccessKey(r, actor, owner.TenantID, key, audit.EventTypeAccessKeyCreated, audit.ActionCreate)
	return key, nil
}

// deleteAccessKey deletes key, of owner's tenant, on every node: the deletion
// log keeps a node that still has it from sending it back. It is audited as
// deleted by actor. The console and the IAM API delete keys here.
func (s *Server) deleteAccessKey(r *http.Request, actor *auth.User, ownerTenantID string, key *auth.AccessKey) error {
	ctx := r.Context()
	if err := s.authManager.RevokeAccessKey(ctx, key.AccessKeyID); err != nil {
		return err
	}
	s.recordClusterDeletion(ctx, cluster.EntityTypeAccessKey, key.AccessKeyID, 0, "access key")
	s.sendAccessKeys(ctx)
	s.auditAccessKey(r, actor, ownerTenantID, key, audit.EventTypeAccessKeyDeleted, audit.ActionDelete)
	return nil
}

// setAccessKeyStatus turns key, of owner's tenant, on (active) or off
// (inactive) on every node, audited as done by actor. The console and the IAM
// API turn keys here.
func (s *Server) setAccessKeyStatus(r *http.Request, actor *auth.User, ownerTenantID string, key *auth.AccessKey, status string) error {
	if err := s.authManager.SetAccessKeyStatus(r.Context(), key.AccessKeyID, status); err != nil {
		return err
	}
	s.sendAccessKeys(r.Context())
	event := audit.EventTypeAccessKeyActivated
	if status == auth.AccessKeyStatusInactive {
		event = audit.EventTypeAccessKeyDeactivated
	}
	s.auditAccessKey(r, actor, ownerTenantID, key, event, audit.ActionUpdate)
	return nil
}

// sendAccessKeys sends the keys changed here to the other nodes now, not at
// their next sync.
func (s *Server) sendAccessKeys(ctx context.Context) {
	if s.accessKeySyncMgr != nil {
		s.accessKeySyncMgr.TriggerSync(ctx)
	}
}

// recordClusterDeletion records, in a cluster, the deletion of an entity made
// here, dated after its last change: the other nodes remove their copy and do
// not send it back. noun names the entity in the log.
func (s *Server) recordClusterDeletion(ctx context.Context, entityType, id string, lastChange int64, noun string) {
	if s.clusterManager == nil || !s.clusterManager.IsClusterEnabled() {
		return
	}
	nodeID, _ := s.clusterManager.GetLocalNodeID(ctx)
	if err := cluster.RecordDeletion(ctx, s.db, entityType, id, nodeID, cluster.DeletedAfter(lastChange)); err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{"entity_type": entityType, "entity_id": id}).
			Warn("Failed to record " + noun + " deletion tombstone")
	}
}

// auditAccessKey records what actor did to key: the event names who did it,
// its details the key's owner.
func (s *Server) auditAccessKey(r *http.Request, actor *auth.User, tenantID string, key *auth.AccessKey, eventType, action string) {
	s.logAuditEvent(r.Context(), &audit.AuditEvent{
		TenantID:     tenantID,
		UserID:       actor.ID,
		Username:     actor.Username,
		EventType:    eventType,
		ResourceType: audit.ResourceTypeAccessKey,
		ResourceID:   key.AccessKeyID,
		ResourceName: key.AccessKeyID,
		Action:       action,
		Status:       audit.StatusSuccess,
		IPAddress:    getClientIP(r, s.proxyTrust()),
		UserAgent:    r.Header.Get("User-Agent"),
		Details:      map[string]interface{}{"owner_user_id": key.UserID},
	})
}
