package server

import (
	"net/http"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
)

// iamChange is a change made through IAM as the audit log records it.
type iamChange struct {
	event, resourceType, id, name string
	details                       map[string]interface{}
}

// iamEventActions is the action each kind of IAM change is.
var iamEventActions = map[string]string{
	audit.EventTypeUserCreated:        audit.ActionCreate,
	audit.EventTypeUserDeleted:        audit.ActionDelete,
	audit.EventTypeRoleCreated:        audit.ActionCreate,
	audit.EventTypeRoleUpdated:        audit.ActionUpdate,
	audit.EventTypeRoleDeleted:        audit.ActionDelete,
	audit.EventTypePolicyCreated:      audit.ActionCreate,
	audit.EventTypePolicyUpdated:      audit.ActionUpdate,
	audit.EventTypePolicyDeleted:      audit.ActionDelete,
	audit.EventTypePermissionsChanged: audit.ActionUpdate,
}

// iamRoleChange is a change to the role name.
func iamRoleChange(event, name string) iamChange {
	return iamChange{event: event, resourceType: audit.ResourceTypeRole, id: name, name: name}
}

// iamPolicyChange is a change to the managed policy name.
func iamPolicyChange(event, name string, details map[string]interface{}) iamChange {
	return iamChange{event: event, resourceType: audit.ResourceTypePolicy, id: name, name: name, details: details}
}

// iamTargetNames is the request field that names each kind of IAM target.
var iamTargetNames = map[string]string{
	auth.IAMTargetUser:  "UserName",
	auth.IAMTargetGroup: "GroupName",
	auth.IAMTargetRole:  "RoleName",
}

// iamPermissionsChange is a change to what the identity an IAM request names
// holds: policy put on it, attached to it or taken from it.
func iamPermissionsChange(r *http.Request, targetType, targetID, policy string) iamChange {
	return iamChange{event: audit.EventTypePermissionsChanged, resourceType: targetType, id: targetID,
		name: r.PostForm.Get(iamTargetNames[targetType]), details: map[string]interface{}{"policy": policy}}
}

// auditIAMChange records a change the caller made through IAM: by the AWS
// API when the request has an Action, in the console otherwise. Both have
// authorized the caller before.
func (s *Server) auditIAMChange(r *http.Request, change iamChange) {
	caller := s.getAuthUser(r)
	details := map[string]interface{}{"method": "console"}
	if action := r.PostForm.Get("Action"); action != "" {
		details = map[string]interface{}{"method": "aws-iam", "iam_action": action}
	}
	for key, value := range change.details {
		details[key] = value
	}
	s.logAuditEvent(r.Context(), &audit.AuditEvent{
		TenantID:     caller.TenantID,
		UserID:       caller.ID,
		Username:     caller.Username,
		EventType:    change.event,
		ResourceType: change.resourceType,
		ResourceID:   change.id,
		ResourceName: change.name,
		Action:       iamEventActions[change.event],
		Status:       audit.StatusSuccess,
		IPAddress:    getClientIP(r, s.proxyTrust()),
		UserAgent:    r.Header.Get("User-Agent"),
		Details:      details,
	})
}
