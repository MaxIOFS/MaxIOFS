package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
)

// adminChange is a change an administrator made as the audit log records it.
type adminChange struct {
	event, resourceType, id, name string
	details                       map[string]interface{}
}

// changeAction is the action an event that ends in what was done is.
func changeAction(event string) string {
	switch event[strings.LastIndex(event, "_")+1:] {
	case "created", "added":
		return audit.ActionCreate
	case "deleted", "removed":
		return audit.ActionDelete
	}
	return audit.ActionUpdate
}

// iamRoleChange is a change to the role name.
func iamRoleChange(event, name string) adminChange {
	return adminChange{event: event, resourceType: audit.ResourceTypeRole, id: name, name: name}
}

// iamPolicyChange is a change to the managed policy name.
func iamPolicyChange(event, name string, details map[string]interface{}) adminChange {
	return adminChange{event: event, resourceType: audit.ResourceTypePolicy, id: name, name: name, details: details}
}

// iamTargetNames is the request field that names each kind of IAM target.
var iamTargetNames = map[string]string{
	auth.IAMTargetUser:  "UserName",
	auth.IAMTargetGroup: "GroupName",
	auth.IAMTargetRole:  "RoleName",
}

// iamPermissionsChange is a change to what the identity an IAM request names
// holds: policy put on it, attached to it or taken from it.
func iamPermissionsChange(r *http.Request, targetType, targetID, policy string) adminChange {
	return adminChange{event: audit.EventTypePermissionsChanged, resourceType: targetType, id: targetID,
		name: r.PostForm.Get(iamTargetNames[targetType]), details: map[string]interface{}{"policy": policy}}
}

// auditChange records, of the caller's tenant, a change the caller made.
func (s *Server) auditChange(r *http.Request, change adminChange) {
	s.auditTenantChange(r, s.getAuthUser(r).TenantID, change)
}

// auditBucketChange records a change the caller made to a bucket of tenantID.
func (s *Server) auditBucketChange(r *http.Request, tenantID, bucketName, event string, details map[string]interface{}) {
	s.auditTenantChange(r, tenantID, adminChange{event: event, resourceType: audit.ResourceTypeBucket,
		id: bucketName, name: bucketName, details: details})
}

// auditObjectChange records a change the caller made to an object of a
// bucket of tenantID.
func (s *Server) auditObjectChange(r *http.Request, tenantID, bucketName, key, event string, details map[string]interface{}) {
	details["bucket"] = bucketName
	s.auditTenantChange(r, tenantID, adminChange{event: event, resourceType: audit.ResourceTypeObject,
		id: key, name: key, details: details})
}

// nodeName is the name of a node of the cluster, or its ID when it cannot be
// read.
func (s *Server) nodeName(ctx context.Context, nodeID string) string {
	if node, err := s.clusterManager.GetNode(ctx, nodeID); err == nil {
		return node.Name
	}
	return nodeID
}

// auditNodeChange records a change the caller made to a node of the cluster.
func (s *Server) auditNodeChange(r *http.Request, event, nodeID, name string, details map[string]interface{}) {
	s.auditChange(r, adminChange{event: event, resourceType: audit.ResourceTypeSystem, id: nodeID, name: name, details: details})
}

// auditClusterChange records a change the caller made to the cluster.
func (s *Server) auditClusterChange(r *http.Request, change string, details map[string]interface{}) {
	details["change"] = change
	s.auditChange(r, adminChange{event: audit.EventTypeClusterChanged, resourceType: audit.ResourceTypeSystem,
		id: "cluster", name: "cluster", details: details})
}

// auditTenantChange records, of tenantID, a change the caller made: by the
// AWS API when the request has an Action, in the console otherwise. Both have
// authorized the caller before.
func (s *Server) auditTenantChange(r *http.Request, tenantID string, change adminChange) {
	caller := s.getAuthUser(r)
	details := map[string]interface{}{"method": "console"}
	if action := r.PostForm.Get("Action"); action != "" {
		details = map[string]interface{}{"method": "aws-iam", "iam_action": action}
	}
	for key, value := range change.details {
		details[key] = value
	}
	s.logAuditEvent(r.Context(), &audit.AuditEvent{
		TenantID:     tenantID,
		UserID:       caller.ID,
		Username:     caller.Username,
		EventType:    change.event,
		ResourceType: change.resourceType,
		ResourceID:   change.id,
		ResourceName: change.name,
		Action:       changeAction(change.event),
		Status:       audit.StatusSuccess,
		IPAddress:    getClientIP(r, s.proxyTrust()),
		UserAgent:    r.Header.Get("User-Agent"),
		Details:      details,
	})
}
