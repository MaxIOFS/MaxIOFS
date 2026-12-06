package server

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const readObjects = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}]}`

// auditedChange is what the audit log says a change was: its type, the kind
// of resource and the resource's name.
type auditedChange struct{ event, resource, name string }

// auditedChanges are the changes of the given types the audit log holds, each
// checked to name actor as who made it.
func auditedChanges(t *testing.T, s *Server, actor *auth.User, types ...string) []auditedChange {
	t.Helper()
	var out []auditedChange
	for _, kind := range types {
		for _, e := range auditedEvents(t, s, kind) {
			assert.Equal(t, actor.ID, e.UserID, "who made %s %s", kind, e.ResourceName)
			assert.Equal(t, actor.Username, e.Username)
			out = append(out, auditedChange{e.EventType, e.ResourceType, e.ResourceName})
		}
	}
	return out
}

var iamChangeTypes = []string{
	audit.EventTypeUserCreated, audit.EventTypeUserDeleted,
	audit.EventTypeRoleCreated, audit.EventTypeRoleUpdated, audit.EventTypeRoleDeleted,
	audit.EventTypePolicyCreated, audit.EventTypePolicyUpdated, audit.EventTypePolicyDeleted,
	audit.EventTypePermissionsChanged,
}

// Each change made through the IAM API is audited once, as what it changed,
// with who made it and from where.
func TestEachIAMChangeIsAuditedOnceAsWhatItChanged(t *testing.T) {
	s := auditedNode(t)
	admin := storedUser(t, s, "admin")
	arn := auth.IAMPolicyARN("read")
	steps := []struct {
		form url.Values
		want auditedChange
	}{
		{url.Values{"Action": {"CreateUser"}, "UserName": {"svc"}},
			auditedChange{audit.EventTypeUserCreated, audit.ResourceTypeUser, "svc"}},
		{url.Values{"Action": {"CreateRole"}, "RoleName": {"reader"}, "AssumeRolePolicyDocument": {trustAnyone}},
			auditedChange{audit.EventTypeRoleCreated, audit.ResourceTypeRole, "reader"}},
		{url.Values{"Action": {"UpdateAssumeRolePolicy"}, "RoleName": {"reader"}, "PolicyDocument": {trustAnyone}},
			auditedChange{audit.EventTypeRoleUpdated, audit.ResourceTypeRole, "reader"}},
		{url.Values{"Action": {"CreatePolicy"}, "PolicyName": {"read"}, "PolicyDocument": {readObjects}},
			auditedChange{audit.EventTypePolicyCreated, audit.ResourceTypePolicy, "read"}},
		{url.Values{"Action": {"CreatePolicyVersion"}, "PolicyArn": {arn}, "PolicyDocument": {readObjects}, "SetAsDefault": {"true"}},
			auditedChange{audit.EventTypePolicyUpdated, audit.ResourceTypePolicy, "read"}},
		{url.Values{"Action": {"SetDefaultPolicyVersion"}, "PolicyArn": {arn}, "VersionId": {"v1"}},
			auditedChange{audit.EventTypePolicyUpdated, audit.ResourceTypePolicy, "read"}},
		{url.Values{"Action": {"DeletePolicyVersion"}, "PolicyArn": {arn}, "VersionId": {"v2"}},
			auditedChange{audit.EventTypePolicyUpdated, audit.ResourceTypePolicy, "read"}},
		{url.Values{"Action": {"AttachUserPolicy"}, "UserName": {"svc"}, "PolicyArn": {arn}},
			auditedChange{audit.EventTypePermissionsChanged, audit.ResourceTypeUser, "svc"}},
		{url.Values{"Action": {"DetachUserPolicy"}, "UserName": {"svc"}, "PolicyArn": {arn}},
			auditedChange{audit.EventTypePermissionsChanged, audit.ResourceTypeUser, "svc"}},
		{url.Values{"Action": {"PutRolePolicy"}, "RoleName": {"reader"}, "PolicyName": {"own"}, "PolicyDocument": {readObjects}},
			auditedChange{audit.EventTypePermissionsChanged, audit.ResourceTypeRole, "reader"}},
		{url.Values{"Action": {"DeleteRolePolicy"}, "RoleName": {"reader"}, "PolicyName": {"own"}},
			auditedChange{audit.EventTypePermissionsChanged, audit.ResourceTypeRole, "reader"}},
		{url.Values{"Action": {"DeleteRole"}, "RoleName": {"reader"}},
			auditedChange{audit.EventTypeRoleDeleted, audit.ResourceTypeRole, "reader"}},
		{url.Values{"Action": {"DeletePolicy"}, "PolicyArn": {arn}},
			auditedChange{audit.EventTypePolicyDeleted, audit.ResourceTypePolicy, "read"}},
		{url.Values{"Action": {"DeleteUser"}, "UserName": {"svc"}},
			auditedChange{audit.EventTypeUserDeleted, audit.ResourceTypeUser, "svc"}},
	}
	var want []auditedChange
	for _, step := range steps {
		rec := postIAMFormTo(t, s, step.form, admin)
		require.Equal(t, http.StatusOK, rec.Code, "%s: %s", step.form.Get("Action"), rec.Body.String())
		want = append(want, step.want)
	}

	assert.ElementsMatch(t, want, auditedChanges(t, s, admin, iamChangeTypes...))
	versions := map[string]map[string]interface{}{}
	for _, e := range auditedEvents(t, s, audit.EventTypePolicyUpdated) {
		assert.Equal(t, "10.56.0.2", e.IPAddress)
		assert.Equal(t, "aws-iam", e.Details["method"])
		versions[e.Details["iam_action"].(string)] = e.Details
	}
	assert.Equal(t, map[string]map[string]interface{}{
		"CreatePolicyVersion":     {"method": "aws-iam", "iam_action": "CreatePolicyVersion", "version": "v2", "default": true},
		"SetDefaultPolicyVersion": {"method": "aws-iam", "iam_action": "SetDefaultPolicyVersion", "version": "v1", "default": true},
		"DeletePolicyVersion":     {"method": "aws-iam", "iam_action": "DeletePolicyVersion", "version": "v2"},
	}, versions, "which version each change was")
}

// The same changes made in the console are audited the same way.
func TestEachIAMChangeMadeInTheConsoleIsAudited(t *testing.T) {
	s := auditedNode(t)
	admin := storedUser(t, s, "admin")
	consoleUserOf(t, s, "member", "", auth.RoleUser)
	steps := []struct {
		handler http.HandlerFunc
		method  string
		vars    map[string]string
		body    string
		want    auditedChange
	}{
		{s.handleCreateIAMPolicy, http.MethodPost, nil, `{"name":"read","document":` + readObjects + `}`,
			auditedChange{audit.EventTypePolicyCreated, audit.ResourceTypePolicy, "read"}},
		{s.handleCreateIAMPolicy, http.MethodPost, nil, `{"name":"read","document":` + readObjects + `}`,
			auditedChange{audit.EventTypePolicyUpdated, audit.ResourceTypePolicy, "read"}},
		{s.handleCreateIAMRole, http.MethodPost, nil, `{"name":"reader","permissions":` + readObjects + `}`,
			auditedChange{audit.EventTypeRoleCreated, audit.ResourceTypeRole, "reader"}},
		{s.handleCreateIAMRole, http.MethodPost, nil, `{"name":"reader","policies":["read"],"trustPolicy":` + trustAnyone + `}`,
			auditedChange{audit.EventTypeRoleUpdated, audit.ResourceTypeRole, "reader"}},
		{s.handleSetUserPermissions, http.MethodPut, map[string]string{"id": "member"}, `{"global":["iam:*"],"buckets":[]}`,
			auditedChange{audit.EventTypePermissionsChanged, audit.ResourceTypeUser, "member"}},
		{s.handleDeleteIAMRole, http.MethodDelete, map[string]string{"name": "reader"}, "",
			auditedChange{audit.EventTypeRoleDeleted, audit.ResourceTypeRole, "reader"}},
		{s.handleDeleteIAMPolicy, http.MethodDelete, map[string]string{"name": "read"}, "",
			auditedChange{audit.EventTypePolicyDeleted, audit.ResourceTypePolicy, "read"}},
	}
	// A change refused is not audited: a tenant administrator grants only what
	// it holds.
	require.NoError(t, s.authManager.CreateTenant(context.Background(), &auth.Tenant{ID: "acme", Name: "acme", Status: "active"}))
	tenantAdmin := consoleUserOf(t, s, "acme-admin", "acme", auth.RoleAdmin)
	consoleUserOf(t, s, "acme-user", "acme", auth.RoleUser)
	rec := consoleAs(tenantAdmin, s.handleSetUserPermissions, http.MethodPut, map[string]string{"id": "acme-user"}, `{"global":["iam:*"],"buckets":[]}`)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	var want []auditedChange
	for _, step := range steps {
		rec := consoleAs(admin, step.handler, step.method, step.vars, step.body)
		require.Equal(t, http.StatusOK, rec.Code, "%s: %s", step.want.event, rec.Body.String())
		want = append(want, step.want)
	}

	assert.ElementsMatch(t, want, auditedChanges(t, s, admin, iamChangeTypes...))
	for _, e := range auditedEvents(t, s, audit.EventTypePermissionsChanged) {
		assert.Equal(t, "console", e.Details["method"])
	}
	updated := auditedEvents(t, s, audit.EventTypePolicyUpdated)
	require.Len(t, updated, 1)
	assert.Equal(t, map[string]interface{}{"method": "console", "version": "v2", "default": true}, updated[0].Details,
		"the version the console made, the default")
}

// A role or an IAM user is deleted only once what it holds is read whole, by
// the IAM API and in the console: a deletion that could not tell the other
// nodes what to drop is refused, and the identity stays.
func TestAnIAMIdentityIsDeletedOnlyWhenWhatItHoldsIsRead(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	im := s.authManager.(auth.IAMManager)
	unreadable := func(targetType, targetID string) {
		_, err := s.db.ExecContext(ctx, `INSERT INTO iam_inline_policies (target_type, target_id, name, document, created_at, updated_at)
			VALUES (?, ?, 'p', '{}', 0, 'not a time')`, targetType, targetID)
		require.NoError(t, err)
	}
	for _, role := range []string{"api-role", "console-role"} {
		rec := postIAMFormTo(t, s, url.Values{"Action": {"CreateRole"}, "RoleName": {role}, "AssumeRolePolicyDocument": {trustAnyone}}, admin)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		unreadable(auth.IAMTargetRole, role)
	}
	rec := postIAMFormTo(t, s, url.Values{"Action": {"CreateUser"}, "UserName": {"svc"}}, admin)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	svc, err := im.GetIAMUser(ctx, "svc")
	require.NoError(t, err)
	unreadable(auth.IAMTargetUser, svc.ID)

	rec = postIAMFormTo(t, s, url.Values{"Action": {"DeleteRole"}, "RoleName": {"api-role"}}, admin)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	rec = consoleAs(admin, s.handleDeleteIAMRole, http.MethodDelete, map[string]string{"name": "console-role"}, "")
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	rec = postIAMFormTo(t, s, url.Values{"Action": {"DeleteUser"}, "UserName": {"svc"}}, admin)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())

	for _, role := range []string{"api-role", "console-role"} {
		_, err := im.GetIAMRole(ctx, role)
		assert.NoError(t, err, "%s stays", role)
	}
	_, err = im.GetIAMUser(ctx, "svc")
	assert.NoError(t, err, "the user stays")
}
