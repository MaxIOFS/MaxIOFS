package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/sirupsen/logrus"
)

type iamPolicyView struct {
	Name        string `json:"name"`
	ARN         string `json:"arn"`
	Description string `json:"description,omitempty"`
	Document    string `json:"document"`
	VersionID   string `json:"versionId"`
	IsBuiltin   bool   `json:"isBuiltin"`
	TenantID    string `json:"tenantId,omitempty"`
	AttachedTo  int    `json:"attachedTo"`
	CreatedAt   int64  `json:"createdAt"`
	UpdatedAt   int64  `json:"updatedAt"`
}

type iamRoleView struct {
	Name               string   `json:"name"`
	ARN                string   `json:"arn"`
	Description        string   `json:"description,omitempty"`
	TrustPolicy        string   `json:"trustPolicy"`
	MaxSessionDuration int      `json:"maxSessionDuration"`
	TenantID           string   `json:"tenantId,omitempty"`
	Policies           []string `json:"policies"`
	CreatedAt          int64    `json:"createdAt"`
}

// iamManagerOrError resolves the IAM manager and checks the caller is a global
// admin, writing the error response itself when either fails.
func (s *Server) iamManagerOrError(w http.ResponseWriter, r *http.Request) (auth.IAMManager, bool) {
	user := s.getAuthUser(r)
	if user == nil || !s.isGlobalAdmin(user) {
		s.writeError(w, "Access denied", http.StatusForbidden)
		return nil, false
	}
	im, ok := s.authManager.(auth.IAMManager)
	if !ok {
		s.writeError(w, "IAM is not available on this server", http.StatusServiceUnavailable)
		return nil, false
	}
	return im, true
}

// writeIAMConsoleError maps the IAM errors onto HTTP status codes, so the
// console shows "already exists" or "still attached" rather than a generic
// failure the user cannot act on.
func (s *Server) writeIAMConsoleError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, auth.ErrIAMNoSuchEntity):
		s.writeError(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, auth.ErrIAMEntityExists):
		s.writeError(w, err.Error(), http.StatusConflict)
	case errors.Is(err, auth.ErrIAMDeleteConflict), errors.Is(err, auth.ErrIAMLimitExceeded):
		s.writeError(w, err.Error(), http.StatusConflict)
	case errors.Is(err, auth.ErrIAMInvalidInput):
		s.writeError(w, err.Error(), http.StatusBadRequest)
	default:
		s.writeError(w, err.Error(), http.StatusInternalServerError)
	}
}

// handleListIAMPolicies returns every managed policy with its current document.
func (s *Server) handleListIAMPolicies(w http.ResponseWriter, r *http.Request) {
	im, ok := s.iamManagerOrError(w, r)
	if !ok {
		return
	}

	policies, err := im.ListIAMPolicies(r.Context())
	if err != nil {
		s.writeIAMConsoleError(w, err)
		return
	}

	views := make([]iamPolicyView, 0, len(policies))
	for _, p := range policies {
		views = append(views, iamPolicyView{
			Name:        p.Name,
			ARN:         p.ARN,
			Description: p.Description,
			Document:    p.Document,
			VersionID:   p.DefaultVersionID,
			IsBuiltin:   p.IsBuiltin,
			TenantID:    p.TenantID,
			CreatedAt:   p.CreatedAt,
			UpdatedAt:   p.UpdatedAt,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "policies": views})
}

// handleCreateIAMPolicy creates a managed policy, or adds a version to one that
// already exists. Editing from the console is the same operation AWS calls
// CreatePolicyVersion, so the previous document stays available to roll back to.
func (s *Server) handleCreateIAMPolicy(w http.ResponseWriter, r *http.Request) {
	im, ok := s.iamManagerOrError(w, r)
	if !ok {
		return
	}

	var req struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Document    json.RawMessage `json:"document"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	document := decodeIAMDocument(req.Document)
	if document == "" {
		s.writeError(w, "A policy document is required", http.StatusBadRequest)
		return
	}

	change := iamPolicyChange(audit.EventTypePolicyCreated, req.Name, nil)
	if existing, err := im.GetIAMPolicy(r.Context(), req.Name); err == nil && existing != nil {
		version, err := im.CreateIAMPolicyVersion(r.Context(), req.Name, document, true)
		if err != nil {
			s.writeIAMConsoleError(w, err)
			return
		}
		change = iamPolicyChange(audit.EventTypePolicyUpdated, req.Name,
			map[string]interface{}{"version": version.VersionID, "default": true})
		// The console is global-admin only, so a policy created here belongs to
		// the deployment and every tenant may attach it.
	} else if _, err := im.CreateIAMPolicy(r.Context(), req.Name, "/", req.Description, document, ""); err != nil {
		s.writeIAMConsoleError(w, err)
		return
	}

	s.auditIAMChange(r, change)
	s.afterIAMWrite(r.Context())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// handleDeleteIAMPolicy removes a managed policy.
func (s *Server) handleDeleteIAMPolicy(w http.ResponseWriter, r *http.Request) {
	im, ok := s.iamManagerOrError(w, r)
	if !ok {
		return
	}

	name := mux.Vars(r)["name"]
	gone := s.iamAboutToDelete(r.Context(), cluster.EntityTypeIAMPolicy, name)
	if err := im.DeleteIAMPolicy(r.Context(), name); err != nil {
		s.writeIAMConsoleError(w, err)
		return
	}

	s.recordIAMDeletions(r.Context(), gone)
	s.auditIAMChange(r, iamPolicyChange(audit.EventTypePolicyDeleted, name, nil))
	s.afterIAMWrite(r.Context())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// handleListIAMRoles returns every role with the policies attached to it. The
// administrator of a tenant gets the roles it may give its users, for the
// Create User form; the rest of IAM is a global administrator's.
func (s *Server) handleListIAMRoles(w http.ResponseWriter, r *http.Request) {
	caller := s.getAuthUser(r)
	tenantAdmin := caller != nil && caller.TenantID != "" && s.isAdmin(caller)
	var im auth.IAMManager
	if tenantAdmin {
		var ok bool
		if im, ok = s.authManager.(auth.IAMManager); !ok {
			s.writeError(w, "IAM is not available on this server", http.StatusServiceUnavailable)
			return
		}
	} else {
		var ok bool
		if im, ok = s.iamManagerOrError(w, r); !ok {
			return
		}
	}

	roles, err := im.ListIAMRoles(r.Context())
	if err != nil {
		s.writeIAMConsoleError(w, err)
		return
	}

	views := make([]iamRoleView, 0, len(roles))
	for _, role := range roles {
		if tenantAdmin && !s.tenantAdminAssigns(r, caller, role) {
			continue
		}
		view := iamRoleView{
			Name:               role.Name,
			ARN:                role.ARN,
			Description:        role.Description,
			TrustPolicy:        role.AssumeRolePolicy,
			MaxSessionDuration: role.MaxSessionDuration,
			TenantID:           role.TenantID,
			Policies:           []string{},
			CreatedAt:          role.CreatedAt,
		}
		if attached, err := im.ListAttachedIAMPolicies(r.Context(), auth.IAMTargetRole, role.Name); err == nil {
			for _, p := range attached {
				view.Policies = append(view.Policies, p.Name)
			}
		}
		if inline, err := im.ListIAMInlinePolicies(r.Context(), auth.IAMTargetRole, role.Name); err == nil {
			for _, p := range inline {
				view.Policies = append(view.Policies, p.Name+" (inline)")
			}
		}
		views = append(views, view)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "roles": views})
}

// tenantAdminAssigns reports whether the administrator of a tenant may give
// role to its users: a role of its tenant or of every tenant, not an
// administrator role, within what it holds.
func (s *Server) tenantAdminAssigns(r *http.Request, caller *auth.User, role *auth.IAMRole) bool {
	if role.TenantID != "" && role.TenantID != caller.TenantID {
		return false
	}
	if containsAdminRole([]string{role.Name}) {
		return false
	}
	documents, ok := s.documentsOfRoles([]string{role.Name}, caller.TenantID)
	return ok && s.grantBeyondCaller(r, documents) == ""
}

// handleCreateIAMRole creates a role, or replaces the trust policy of one that
// already exists.
func (s *Server) handleCreateIAMRole(w http.ResponseWriter, r *http.Request) {
	im, ok := s.iamManagerOrError(w, r)
	if !ok {
		return
	}
	var req consoleIAMRole
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	change, err := saveIAMRole(r.Context(), im, &req)
	if err == nil {
		err = grantIAMRole(r.Context(), im, &req)
	}
	if err != nil {
		s.writeIAMConsoleError(w, err)
		return
	}
	s.auditIAMChange(r, change)
	s.afterIAMWrite(r.Context())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// consoleIAMRole is a role as the console creates or edits it.
type consoleIAMRole struct {
	Name               string          `json:"name"`
	Description        string          `json:"description"`
	TrustPolicy        json.RawMessage `json:"trustPolicy"`
	Permissions        json.RawMessage `json:"permissions"`
	MaxSessionDuration int             `json:"maxSessionDuration"`
	TenantID           string          `json:"tenantId"`
	Policies           []string        `json:"policies"`
}

// saveIAMRole creates the role req names, or gives the one that exists req's
// trust policy, and says which it did. A trust policy is optional: without
// one the role is assigned to users, with one it can also be assumed through
// AssumeRole.
func saveIAMRole(ctx context.Context, im auth.IAMManager, req *consoleIAMRole) (iamChange, error) {
	trust := decodeIAMDocument(req.TrustPolicy)
	if existing, err := im.GetIAMRole(ctx, req.Name); err == nil && existing != nil {
		if trust != "" {
			if err := im.UpdateIAMRoleTrustPolicy(ctx, req.Name, trust); err != nil {
				return iamChange{}, err
			}
		}
		return iamRoleChange(audit.EventTypeRoleUpdated, req.Name), nil
	}
	_, err := im.CreateIAMRole(ctx, req.Name, "/", req.Description, trust, req.MaxSessionDuration, req.TenantID)
	return iamRoleChange(audit.EventTypeRoleCreated, req.Name), err
}

// grantIAMRole gives the role what req says it may do: its permissions, as an
// inline policy on it like every other permission, and the policies to attach.
func grantIAMRole(ctx context.Context, im auth.IAMManager, req *consoleIAMRole) error {
	if permissions := decodeIAMDocument(req.Permissions); permissions != "" {
		if err := im.PutIAMInlinePolicy(ctx, auth.IAMTargetRole, req.Name, "permissions", permissions); err != nil {
			return err
		}
	}
	for _, policyName := range req.Policies {
		if err := im.AttachIAMPolicy(ctx, policyName, auth.IAMTargetRole, req.Name); err != nil {
			return err
		}
	}
	return nil
}

// handleDeleteIAMRole removes a role. Sessions issued from it stop working
// immediately, because role permissions are resolved live.
func (s *Server) handleDeleteIAMRole(w http.ResponseWriter, r *http.Request) {
	im, ok := s.iamManagerOrError(w, r)
	if !ok {
		return
	}

	name := mux.Vars(r)["name"]
	role := s.iamAboutToDelete(r.Context(), cluster.EntityTypeIAMRole, name)
	held, err := s.iamHeldByTargets(r.Context(), auth.IAMTargetRole, name)
	if err != nil {
		s.writeError(w, "Failed to read what the role holds: "+err.Error(), http.StatusInternalServerError)
		return
	}

	if err := im.DeleteIAMRole(r.Context(), name); err != nil {
		s.writeIAMConsoleError(w, err)
		return
	}
	s.recordIAMDeletions(r.Context(), role, held)
	s.auditIAMChange(r, iamRoleChange(audit.EventTypeRoleDeleted, name))

	s.afterIAMWrite(r.Context())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// decodeIAMDocument accepts a policy sent either as a JSON object or as a JSON
// string containing the document. The console editor produces the second and
// anything pasted from an AWS example produces the first.
func decodeIAMDocument(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return asString
	}
	return string(raw)
}

// recordBucketOwnerPolicy removes the policies naming a bucket and, for a
// bucket just created, writes the one that gives it to its creator.
func (s *Server) recordBucketOwnerPolicy(bucketName, tenantID, ownerID string, created bool) {
	store, ok := s.authManager.(interface {
		GrantBucketOwnerPolicy(bucketName, ownerType, ownerID string) error
		RevokeBucketPolicies(bucketName string) ([]auth.InlinePolicyRef, error)
	})
	if !ok {
		return
	}

	// The policies naming the bucket go with it; a new bucket of the name
	// starts without those a former one left.
	revoked, err := store.RevokeBucketPolicies(bucketName)
	if err != nil {
		logrus.WithError(err).WithField("bucket", bucketName).Warn("Failed to remove the policies naming a bucket")
		return
	}
	if len(revoked) > 0 {
		gone := make([]iamDeletion, 0, len(revoked))
		for _, ref := range revoked {
			gone = append(gone, iamDeletion{entityType: cluster.EntityTypeIAMInlinePolicy,
				id: cluster.IAMInlinePolicyID(ref.TargetType, ref.TargetID, ref.Name), lastChange: ref.UpdatedAt})
		}
		s.recordIAMDeletions(context.Background(), gone)
	}
	if !created {
		return
	}

	if ownerID == "" {
		logrus.WithField("bucket", bucketName).
			Warn("Bucket created without an owner; no owner policy was written for it")
		return
	}

	if err := store.GrantBucketOwnerPolicy(bucketName, "user", ownerID); err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{
			"bucket": bucketName, "owner": ownerID,
		}).Warn("Failed to record bucket owner policy")
	}
}

// handleListPermissionCatalog returns every assignable permission, grouped, so
// the console can offer them as boxes to tick.
func (s *Server) handleListPermissionCatalog(w http.ResponseWriter, r *http.Request) {
	store, ok := s.authManager.(interface {
		ListPermissionCatalog() ([]auth.PermissionGroup, error)
	})
	if !ok {
		s.writeError(w, "Permission catalogue not available", http.StatusServiceUnavailable)
		return
	}

	groups, err := store.ListPermissionCatalog()
	if err != nil {
		s.writeError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "groups": groups})
}

// handleGetUserPermissions returns which permissions a user holds, globally and
// per bucket, so the console shows what is already ticked.
func (s *Server) handleGetUserPermissions(w http.ResponseWriter, r *http.Request) {
	store, ok := s.permissionStore(w)
	if !ok {
		return
	}

	target, ok := s.administeredUser(w, r, mux.Vars(r)["id"])
	if !ok {
		return
	}

	permissions, err := store.GetUserPermissions(target.ID)
	if err != nil {
		s.writeIAMConsoleError(w, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "permissions": permissions})
}

// handleSetUserPermissions replaces a user's selection.
func (s *Server) handleSetUserPermissions(w http.ResponseWriter, r *http.Request) {
	store, ok := s.permissionStore(w)
	if !ok {
		return
	}

	var permissions auth.UserPermissions
	if err := json.NewDecoder(r.Body).Decode(&permissions); err != nil {
		s.writeError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if grantsAdministration(&permissions) && !s.isGlobalAdmin(s.getAuthUser(r)) {
		s.writeError(w, "Only a super administrator can grant administration permissions",
			http.StatusForbidden)
		return
	}

	target, ok := s.administeredUser(w, r, mux.Vars(r)["id"])
	if !ok {
		return
	}
	if refusal := administrationKindRefusal(target, &permissions); refusal != "" {
		s.writeError(w, refusal, http.StatusBadRequest)
		return
	}
	if !s.storeUserPermissions(w, r, store, target, &permissions) {
		return
	}

	s.auditIAMChange(r, iamChange{event: audit.EventTypePermissionsChanged, resourceType: audit.ResourceTypeUser,
		id: target.ID, name: target.Username})
	s.afterIAMWrite(r.Context())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// administrationKindRefusal is why permissions do not fit target, or "".
// Each administration permission is of one kind of user: a tenant is
// administered by one of its users, the deployment by a user of no tenant.
func administrationKindRefusal(target *auth.User, permissions *auth.UserPermissions) string {
	if target.TenantID == "" && selects(permissions, auth.ActionTenantAdmin) {
		return "The tenant administrator permission is for a user that belongs to a tenant"
	}
	if target.TenantID != "" && selects(permissions, auth.ActionSuperAdmin) {
		return "The super administrator permission is for a user that belongs to no tenant"
	}
	return ""
}

// storeUserPermissions gives target permissions when the caller holds what
// they add, and otherwise answers the request and reports false.
func (s *Server) storeUserPermissions(w http.ResponseWriter, r *http.Request, store userPermissionStore,
	target *auth.User, permissions *auth.UserPermissions) bool {
	current, err := store.GetUserPermissions(target.ID)
	if err != nil {
		s.writeIAMConsoleError(w, err)
		return false
	}
	if s.refuseBeyondCaller(w, r, auth.SelectionDocuments(addedPermissions(permissions, current))) {
		return false
	}
	if err := store.SetUserPermissions(target.ID, permissions); err != nil {
		s.writeIAMConsoleError(w, err)
		return false
	}
	return true
}

// grantsAdministration reports whether a selection contains either of the
// administration permissions.
func grantsAdministration(permissions *auth.UserPermissions) bool {
	for _, action := range permissions.Global {
		if action == auth.ActionSuperAdmin || action == auth.ActionTenantAdmin {
			return true
		}
	}
	for _, grant := range permissions.Buckets {
		for _, action := range grant.Actions {
			if action == auth.ActionSuperAdmin || action == auth.ActionTenantAdmin {
				return true
			}
		}
	}
	return false
}

// selects reports whether a selection contains action, anywhere or on a bucket.
func selects(permissions *auth.UserPermissions, action string) bool {
	for _, held := range permissions.Global {
		if held == action {
			return true
		}
	}
	for _, grant := range permissions.Buckets {
		for _, held := range grant.Actions {
			if held == action {
				return true
			}
		}
	}
	return false
}

// administeredUser is the user id names, when the caller administers it: a
// global administrator every user, the administrator of a tenant the users
// of its tenant. It answers the refusal itself.
func (s *Server) administeredUser(w http.ResponseWriter, r *http.Request, id string) (*auth.User, bool) {
	caller := s.getAuthUser(r)
	if caller == nil || !s.isAdmin(caller) {
		s.writeError(w, "Access denied", http.StatusForbidden)
		return nil, false
	}
	target, err := s.authManager.GetUser(r.Context(), id)
	if errors.Is(err, auth.ErrUserNotFound) {
		s.writeError(w, "User not found", http.StatusNotFound)
		return nil, false
	}
	if err != nil {
		s.writeError(w, err.Error(), http.StatusInternalServerError)
		return nil, false
	}
	if !s.isGlobalAdmin(caller) && target.TenantID != caller.TenantID {
		s.writeError(w, "Access denied", http.StatusForbidden)
		return nil, false
	}
	return target, true
}

// permissionStore resolves the store of users' permissions; who may use it
// on a user is administeredUser's to decide.
// userPermissionStore reads and writes what a user is permitted.
type userPermissionStore interface {
	GetUserPermissions(userID string) (*auth.UserPermissions, error)
	SetUserPermissions(userID string, permissions *auth.UserPermissions) error
}

func (s *Server) permissionStore(w http.ResponseWriter) (userPermissionStore, bool) {
	store, ok := s.authManager.(interface {
		GetUserPermissions(userID string) (*auth.UserPermissions, error)
		SetUserPermissions(userID string, permissions *auth.UserPermissions) error
	})
	if !ok {
		s.writeError(w, "Permissions are not available on this server", http.StatusServiceUnavailable)
		return nil, false
	}
	return store, true
}
