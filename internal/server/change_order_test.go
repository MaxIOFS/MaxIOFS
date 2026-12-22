package server

// In a cluster every node sends the others what it holds, and the later change
// wins: a change made here must be later than the copy it replaces, or the old
// copy of another node comes back over it.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/idp"
	"github.com/maxiofs/maxiofs/internal/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func iamDo(t *testing.T, s *Server, form url.Values) {
	t.Helper()
	rec := postIAMFormTo(t, s, form, storedUser(t, s, "admin"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func intOf(t *testing.T, s *Server, query string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, s.db.QueryRowContext(context.Background(), query, args...).Scan(&n))
	return n
}

// Every kind of row is changed twice in a row, over a copy stamped by a node
// whose clock is ahead: each change is later than the one before.
func TestAChangeHereIsLaterThanTheCopyItReplaces(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	now := time.Now().Unix()
	user := consoleUserOf(t, s, "svc", "", auth.RoleUser)
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "t1", Name: "t1", Status: auth.TenantStatusActive, CreatedAt: now, UpdatedAt: now}))
	require.NoError(t, s.authManager.CreateGroup(ctx, &auth.Group{ID: "g1", Name: "g1", CreatedAt: now, UpdatedAt: now}))
	providers := s.idpManager.Store()
	provider := &idp.IdentityProvider{ID: "p1", Name: "p1", Type: idp.TypeLDAP, Status: idp.StatusActive, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, providers.CreateProvider(provider))
	mapping := &idp.GroupMapping{ID: "m1", ProviderID: "p1", ExternalGroup: "x", Role: "user", CreatedAt: now, UpdatedAt: now}
	require.NoError(t, providers.CreateGroupMapping(mapping))
	target := &logging.TargetConfig{Name: "l1", Type: "syslog", Protocol: "tcp", Host: "10.0.0.1", Port: 514, Format: "rfc5424", FilterLevel: "info"}
	require.NoError(t, s.loggingManager.GetTargetStore().Create(target))
	im := s.authManager.(auth.IAMManager)
	iamDo(t, s, url.Values{"Action": {"CreatePolicy"}, "PolicyName": {"pol"}, "PolicyDocument": {readObjects}})
	_, err := im.CreateIAMRole(ctx, "r1", "/", "", roleTrust, 3600, "")
	require.NoError(t, err)
	put := func() error { return im.PutIAMInlinePolicy(ctx, auth.IAMTargetUser, user.ID, "in", readObjects) }
	require.NoError(t, put())
	version := func(setDefault bool) error {
		_, err := im.CreateIAMPolicyVersion(ctx, "pol", readObjects, setDefault)
		return err
	}
	require.NoError(t, s.authManager.GrantBucketAccess(ctx, "b1", user.ID, "", "read", "admin", 0))
	const setting = "security.session_timeout"

	for _, tc := range []struct {
		name, table, where, column string
		change                     func() error
	}{
		{"tenant", "tenants", "id = 't1'", "updated_at", func() error {
			tenant, err := s.authManager.GetTenant(ctx, "t1")
			require.NoError(t, err)
			return s.authManager.UpdateTenant(ctx, tenant)
		}},
		{"group", "groups", "id = 'g1'", "updated_at", func() error {
			group, err := s.authManager.GetGroup(ctx, "g1")
			require.NoError(t, err)
			return s.authManager.UpdateGroup(ctx, group)
		}},
		{"setting", "system_settings", "key = '" + setting + "'", "updated_at", func() error { return s.settingsManager.Set(setting, "7200") }},
		{"settings in bulk", "system_settings", "key = '" + setting + "'", "updated_at", func() error {
			return s.settingsManager.BulkUpdate(map[string]string{setting: "7200"})
		}},
		{"logging target", "logging_targets", "name = 'l1'", "updated_at", func() error { return s.loggingManager.GetTargetStore().Update(target) }},
		{"identity provider", "identity_providers", "id = 'p1'", "updated_at", func() error { return providers.UpdateProvider(provider) }},
		{"group mapping", "idp_group_mappings", "id = 'm1'", "updated_at", func() error { return providers.UpdateGroupMapping(mapping) }},
		{"group mapping synced", "idp_group_mappings", "id = 'm1'", "updated_at", func() error { return providers.UpdateGroupMappingSyncTime("m1") }},
		{"IAM role", "iam_roles", "name = 'r1'", "updated_at", func() error { return im.UpdateIAMRoleTrustPolicy(ctx, "r1", roleTrust) }},
		{"inline policy", "iam_inline_policies", "name = 'in'", "updated_at", put},
		{"new default version", "iam_policies", "name = 'pol'", "updated_at", func() error { return version(true) }},
		{"default version", "iam_policies", "name = 'pol'", "updated_at", func() error { return im.SetDefaultIAMPolicyVersion(ctx, "pol", "v1") }},
		{"new version", "iam_policies", "name = 'pol'", "updated_at", func() error {
			if err := version(false); err != nil {
				return err
			}
			versions, err := im.ListIAMPolicyVersions(ctx, "pol")
			require.NoError(t, err)
			for _, v := range versions {
				if !v.IsDefault {
					return im.DeleteIAMPolicyVersion(ctx, "pol", v.VersionID)
				}
			}
			return nil
		}},
		{"bucket permission", "bucket_permissions", "bucket_name = 'b1'", "granted_at", func() error {
			return s.authManager.GrantBucketAccess(ctx, "b1", user.ID, "", "write", "admin", 0)
		}},
	} {
		at := "SELECT " + tc.column + " FROM " + tc.table + " WHERE " + tc.where
		last := time.Now().Unix() + 25
		_, err := s.db.ExecContext(ctx, "UPDATE "+tc.table+" SET "+tc.column+" = ? WHERE "+tc.where, last)
		require.NoError(t, err, tc.name)
		for range 2 {
			require.NoError(t, tc.change(), tc.name)
			changed := intOf(t, s, at)
			assert.Greater(t, changed, last, tc.name)
			last = changed
		}
	}
}

// A version of a policy added or deleted without touching the default one is
// a change of the policy too.
func TestAPolicyVersionAddedOrDeletedChangesThePolicy(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	im := s.authManager.(auth.IAMManager)
	iamDo(t, s, url.Values{"Action": {"CreatePolicy"}, "PolicyName": {"pol"}, "PolicyDocument": {readObjects}})
	at := func() int64 { return intOf(t, s, `SELECT updated_at FROM iam_policies WHERE name = 'pol'`) }

	before := at()
	added, err := im.CreateIAMPolicyVersion(ctx, "pol", readObjects, false)
	require.NoError(t, err)
	assert.Greater(t, at(), before, "added")
	before = at()
	require.NoError(t, im.DeleteIAMPolicyVersion(ctx, "pol", added.VersionID))
	assert.Greater(t, at(), before, "deleted")
}

// What is deleted and made again under the same name at once is not taken for
// what was deleted: a node that has the deletion stores it.
func TestWhatIsMadeAgainIsLaterThanItsDeletion(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	user := consoleUserOf(t, s, "svc", "", auth.RoleUser)
	const arn = "arn:aws:iam:::policy/pol"
	policy := url.Values{"Action": {"CreatePolicy"}, "PolicyName": {"pol"}, "PolicyDocument": {readObjects}}
	role := url.Values{"Action": {"CreateRole"}, "RoleName": {"r1"}, "AssumeRolePolicyDocument": {roleTrust}}
	inline := url.Values{"Action": {"PutUserPolicy"}, "UserName": {"svc"}, "PolicyName": {"in"}, "PolicyDocument": {readObjects}}
	attach := url.Values{"Action": {"AttachUserPolicy"}, "UserName": {"svc"}, "PolicyArn": {arn}}
	for _, tc := range []struct {
		name, entityType, id string
		make, remove         url.Values
	}{
		{"policy", cluster.EntityTypeIAMPolicy, "pol", policy, url.Values{"Action": {"DeletePolicy"}, "PolicyArn": {arn}}},
		{"role", cluster.EntityTypeIAMRole, "r1", role, url.Values{"Action": {"DeleteRole"}, "RoleName": {"r1"}}},
		{"inline policy", cluster.EntityTypeIAMInlinePolicy, cluster.IAMInlinePolicyID(auth.IAMTargetUser, user.ID, "in"), inline,
			url.Values{"Action": {"DeleteUserPolicy"}, "UserName": {"svc"}, "PolicyName": {"in"}}},
		{"attachment", cluster.EntityTypeIAMAttachment, cluster.IAMAttachmentID("pol", auth.IAMTargetUser, user.ID), attach,
			url.Values{"Action": {"DetachUserPolicy"}, "UserName": {"svc"}, "PolicyArn": {arn}}},
	} {
		for range 3 {
			iamDo(t, s, tc.make)
			iamDo(t, s, tc.remove)
		}
		iamDo(t, s, tc.make)
		at, held := cluster.EntityUpdatedAt(ctx, s.db, tc.entityType, tc.id)
		require.True(t, held, tc.name)
		deletedAt := cluster.DeletionTime(ctx, s.db, tc.entityType, tc.id)
		require.NotZero(t, deletedAt, tc.name)
		assert.GreaterOrEqual(t, at, deletedAt, tc.name)
	}
}

func sendBucketPermission(t *testing.T, s *Server, p cluster.BucketPermissionData) {
	t.Helper()
	body, err := json.Marshal(p)
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	s.handleReceiveBucketPermissionSync(rec, createClusterAuthenticatedRequest(http.MethodPost,
		"/api/internal/cluster/bucket-permission-sync", bytes.NewReader(body), "node-b"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// A group's permission on a bucket is stored with its group. A copy that names
// nobody, as an earlier release sends a group's, or an older one is not taken.
// Of two permissions of the same group made on two nodes, one is kept.
func TestABucketPermissionFromAnotherNode(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	require.NoError(t, s.authManager.CreateGroup(ctx, &auth.Group{ID: "g1", Name: "g1", CreatedAt: 1, UpdatedAt: 1}))
	group := "g1"
	sent := cluster.BucketPermissionData{ID: "perm-b", BucketName: "b1", GroupID: &group, PermissionLevel: "read", GrantedBy: "admin", GrantedAt: 100}
	held := func() (id, groupID, level string) {
		permissions, err := s.authManager.ListBucketPermissions(ctx, "b1")
		require.NoError(t, err)
		require.Len(t, permissions, 1)
		return permissions[0].ID, permissions[0].GroupID, permissions[0].PermissionLevel
	}
	check := func(what, wantID, wantLevel string) {
		t.Helper()
		id, groupID, level := held()
		assert.Equal(t, []string{wantID, "g1", wantLevel}, []string{id, groupID, level}, what)
	}

	sendBucketPermission(t, s, sent)
	check("new here", "perm-b", "read")
	nobody := sent
	nobody.GroupID, nobody.GrantedAt = nil, 200
	sendBucketPermission(t, s, nobody)
	check("names nobody", "perm-b", "read")
	later := sent
	later.PermissionLevel, later.GrantedAt = "write", 150
	sendBucketPermission(t, s, later)
	check("later", "perm-b", "write")
	sendBucketPermission(t, s, sent)
	check("older", "perm-b", "write")
	other := later
	other.ID, other.PermissionLevel = "perm-c", "admin"
	sendBucketPermission(t, s, other)
	check("another as late: the smaller id is kept", "perm-b", "write")
	other.ID = "perm-a"
	sendBucketPermission(t, s, other)
	check("another as late: the smaller id is kept", "perm-a", "admin")
}

// A new user two nodes send at once is stored once, and neither is refused.
func TestANewUserSentTwiceAtOnceIsStoredOnce(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	user := &cluster.UserData{ID: "iam-1", Username: "twice", Status: "active", Roles: `["user"]`, Policies: "[]", Metadata: "{}", CreatedAt: 1, UpdatedAt: 1}
	require.NoError(t, s.insertSyncedUser(ctx, user))
	require.NoError(t, s.insertSyncedUser(ctx, user))
	assert.Equal(t, int64(1), intOf(t, s, `SELECT COUNT(*) FROM users WHERE username = 'twice'`))
}

// Revoking a tenant's permission on a bucket records the deletion of the
// tenant's policy, so another node does not send it back.
func TestRevokingATenantsBucketPermissionRecordsItsPolicy(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "t1", Name: "t1", Status: auth.TenantStatusActive}))
	require.NoError(t, s.authManager.GrantBucketAccess(ctx, "b1", "", "t1", "read", "admin", 0))
	r := httptest.NewRequest(http.MethodDelete, "/", nil)
	require.NoError(t, s.revokeBucketPermission(r, "b1", "", "", "t1", ""))
	assert.NotZero(t, cluster.DeletionTime(ctx, s.db, cluster.EntityTypeIAMInlinePolicy,
		cluster.IAMInlinePolicyID(auth.IAMTargetTenant, "t1", "bucket-b1")))
}
