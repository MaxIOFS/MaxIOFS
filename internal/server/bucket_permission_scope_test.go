package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A permission on a global bucket goes to global users and groups, one on a
// tenant's bucket to that tenant, its users and its groups: any other would be
// stored and grant nothing.
func TestABucketPermissionGoesOnlyWithinItsBucketsScope(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	tenantAdmin, _ := groupDeleteFixture(t, s)
	consoleUserOf(t, s, "glob-u", "", auth.RoleUser)
	consoleUserOf(t, s, "acme-u", "acme", auth.RoleUser)
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "shared", ""))
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "acme", "acme-b", ""))
	admin, err := s.authManager.GetUser(ctx, "admin")
	require.NoError(t, err)

	for _, c := range []struct {
		name    string
		caller  *auth.User
		bucket  string
		subject string
		want    int
	}{
		{"tenant user, global bucket", admin, "shared", `"userId":"acme-u"`, http.StatusBadRequest},
		{"tenant group, global bucket", admin, "shared", `"groupId":"g-acme"`, http.StatusBadRequest},
		{"global user, global bucket", admin, "shared", `"userId":"glob-u"`, http.StatusOK},
		{"global group, global bucket", admin, "shared", `"groupId":"g-global"`, http.StatusOK},
		{"global user, tenant bucket", tenantAdmin, "acme-b", `"userId":"glob-u"`, http.StatusBadRequest},
		{"other tenant's group, tenant bucket", tenantAdmin, "acme-b", `"groupId":"g-other"`, http.StatusBadRequest},
		{"tenant user, its tenant's bucket", tenantAdmin, "acme-b", `"userId":"acme-u"`, http.StatusOK},
		{"a tenant, global bucket", admin, "shared", `"tenantId":"acme"`, http.StatusBadRequest},
		{"another tenant, tenant bucket", tenantAdmin, "acme-b", `"tenantId":"other"`, http.StatusBadRequest},
		{"its tenant, tenant bucket", tenantAdmin, "acme-b", `"tenantId":"acme"`, http.StatusOK},
	} {
		rec := consoleAs(c.caller, s.handleGrantBucketPermission, http.MethodPost, map[string]string{"bucket": c.bucket},
			`{`+c.subject+`,"permissionLevel":"read"}`)
		assert.Equal(t, c.want, rec.Code, "%s: %s", c.name, rec.Body.String())
	}
	assert.False(t, hasRow(t, s, `SELECT COUNT(*) FROM bucket_permissions WHERE (bucket_name = 'shared' AND bucket_tenant_id = '')
		AND (user_id = 'acme-u' OR tenant_id = 'acme')`), "a refused permission is not stored")
	assert.False(t, hasRow(t, s, `SELECT COUNT(*) FROM bucket_permissions WHERE tenant_id = 'other'`), "nor one for another tenant")
}
