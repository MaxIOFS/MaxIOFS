package server

// An access key made or deleted through the AWS IAM API is made and deleted as
// the console does it: within the tenant's quota, on every node, and audited.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// postIAMFormTo sends an IAM query-protocol request to s, with user in context
// as the S3 auth middleware would leave it.
func postIAMFormTo(t *testing.T, s *Server, form url.Values, user *auth.User) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "10.56.0.2:9999"
	req = req.WithContext(context.WithValue(req.Context(), "user", user))
	rec := httptest.NewRecorder()
	s.handleAWSQueryRequest(rec, req)
	return rec
}

// auditedNode is a cluster node that keeps an audit log.
func auditedNode(t *testing.T) *Server {
	t.Helper()
	s := newClusterTestNodeWith(t, func(cfg *config.Config) { cfg.Audit.Enable = true })
	_, err := s.clusterManager.InitializeCluster(context.Background(), "a", "us-east-1", "https://127.0.0.1:18082")
	require.NoError(t, err)
	return s
}

// auditedEvents are the events of type kind the audit log holds.
func auditedEvents(t *testing.T, s *Server, kind string) []*audit.AuditLog {
	t.Helper()
	s.auditManager.Flush()
	logs, _, err := s.auditManager.GetLogs(context.Background(), &audit.AuditLogFilters{EventType: kind})
	require.NoError(t, err)
	return logs
}

// A key deleted through IAM is deleted on every node: the deletion log keeps
// it from coming back from a node that still has it. The deletion is audited.
func TestAnAccessKeyDeletedThroughIAMIsDeletedOnEveryNode(t *testing.T) {
	s := auditedNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	key, err := s.authManager.GenerateAccessKey(ctx, admin.ID)
	require.NoError(t, err)

	rec := postIAMFormTo(t, s, url.Values{"Action": {"DeleteAccessKey"}, "AccessKeyId": {key.AccessKeyID}}, admin)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	_, err = s.authManager.GetAccessKey(ctx, key.AccessKeyID)
	assert.Error(t, err, "deleted here")
	deleted, err := cluster.HasDeletion(ctx, s.db, cluster.EntityTypeAccessKey, key.AccessKeyID)
	require.NoError(t, err)
	assert.True(t, deleted, "in the deletion log, for the other nodes")

	events := auditedEvents(t, s, audit.EventTypeAccessKeyDeleted)
	require.Len(t, events, 1)
	assert.Equal(t, key.AccessKeyID, events[0].ResourceID)
	assert.Equal(t, admin.ID, events[0].UserID)
}

// A key made through IAM keeps to its tenant's quota, as one made in the
// console, and is audited as a key.
func TestAnAccessKeyMadeThroughIAMKeepsToTheTenantsQuota(t *testing.T) {
	s := auditedNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "small", Name: "small", Status: "active", MaxAccessKeys: 1}))
	member := consoleUserOf(t, s, "small-user", "small", auth.RoleUser)
	create := func() *httptest.ResponseRecorder {
		return postIAMFormTo(t, s, url.Values{"Action": {"CreateAccessKey"}, "UserName": {member.Username}}, admin)
	}

	rec := create()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = create()
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Equal(t, "LimitExceeded", iamErrorCodeOf(t, rec.Body.String()))
	keys, err := s.authManager.ListAccessKeys(ctx, member.ID)
	require.NoError(t, err)
	assert.Len(t, keys, 1)

	events := auditedEvents(t, s, audit.EventTypeAccessKeyCreated)
	require.Len(t, events, 1)
	assert.Equal(t, keys[0].AccessKeyID, events[0].ResourceID)
	assert.Equal(t, "small", events[0].TenantID)
	assert.Empty(t, auditedEvents(t, s, audit.EventTypeUserCreated), "a key is not a user")
}

// A user deleted through IAM is deleted on every node, as one deleted in the
// console: the deletion log keeps a node that still has it, with its keys,
// from sending it back.
func TestAUserDeletedThroughIAMIsDeletedOnEveryNode(t *testing.T) {
	s := auditedNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	rec := postIAMFormTo(t, s, url.Values{"Action": {"CreateUser"}, "UserName": {"svc-gone"}}, admin)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	user, err := s.authManager.GetUserByUsername(ctx, "svc-gone")
	require.NoError(t, err)

	rec = postIAMFormTo(t, s, url.Values{"Action": {"DeleteUser"}, "UserName": {"svc-gone"}}, admin)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	deleted, err := cluster.HasDeletion(ctx, s.db, cluster.EntityTypeUser, user.ID)
	require.NoError(t, err)
	assert.True(t, deleted, "in the deletion log, for the other nodes")
}

// IAM DeleteAccessKey names a key that exists, of the caller's tenant.
func TestIAMDeleteAccessKeyRefusals(t *testing.T) {
	s := auditedNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	key, err := s.authManager.GenerateAccessKey(ctx, admin.ID)
	require.NoError(t, err)
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "t1", Name: "t1", Status: auth.TenantStatusActive}))
	require.NoError(t, s.authManager.CreateUser(ctx, &auth.User{ID: "t1-admin", Username: "t1-admin", TenantID: "t1",
		Status: auth.UserStatusActive, Roles: []string{auth.RoleAdmin}, CreatedAt: 1, UpdatedAt: 1}))
	refusal := func(caller *auth.User, form url.Values) (int, string) {
		rec := postIAMFormTo(t, s, form, caller)
		return rec.Code, iamErrorCodeOf(t, rec.Body.String())
	}

	status, code := refusal(admin, url.Values{"Action": {"DeleteAccessKey"}})
	assert.Equal(t, []any{http.StatusBadRequest, "ValidationError"}, []any{status, code})
	status, code = refusal(admin, url.Values{"Action": {"DeleteAccessKey"}, "AccessKeyId": {"AKIANOSUCHKEY"}})
	assert.Equal(t, []any{http.StatusNotFound, "NoSuchEntity"}, []any{status, code})
	status, code = refusal(storedUser(t, s, "t1-admin"), url.Values{"Action": {"DeleteAccessKey"}, "AccessKeyId": {key.AccessKeyID}})
	assert.Equal(t, []any{http.StatusForbidden, "AccessDenied"}, []any{status, code}, "a key of another tenant")
	_, err = s.authManager.GetAccessKey(ctx, key.AccessKeyID)
	assert.NoError(t, err, "kept")
}
