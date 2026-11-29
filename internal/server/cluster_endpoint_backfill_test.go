package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// This node's inter-node address is the one given, else the one advertised,
// else its cluster listener's host; its port is the listener's, 8082 without
// one. An IPv6 host is written as a URL names one.
func TestTheLocalClusterEndpoint(t *testing.T) {
	for _, tc := range []struct{ override, advertise, listen, want string }{
		{"10.0.0.9", "10.0.0.8", "10.0.0.7:9000", "https://10.0.0.9:9000"},
		{" ", "10.0.0.8", "10.0.0.7:9000", "https://10.0.0.8:9000"},
		{"", "", "10.0.0.7:9000", "https://10.0.0.7:9000"},
		{"", "10.0.0.8", "", "https://10.0.0.8:8082"},
		{"", "fd00::5", ":8082", "https://[fd00::5]:8082"},
	} {
		s := newClusterTestNode(t)
		s.config.ClusterAdvertiseAddress, s.config.ClusterListen = tc.advertise, tc.listen
		got, err := s.resolveLocalClusterEndpoint(httptest.NewRequest(http.MethodGet, "/", nil), tc.override)
		require.NoError(t, err, tc)
		assert.Equal(t, tc.want, got, tc)
	}
	s := newClusterTestNode(t)
	_, err := s.resolveLocalClusterEndpoint(httptest.NewRequest(http.MethodGet, "/", nil), "node1.internal")
	assert.Error(t, err, "an address is an IP")
	s.config.ClusterListen = "0.0.0.0:8082"
	got, err := s.resolveLocalClusterEndpoint(httptest.NewRequest(http.MethodGet, "/", nil), "")
	if err == nil {
		assert.NotContains(t, got, "0.0.0.0", "a listener on every address names no host")
	}
}

// Every bucket owned by a user gets its owner policy, of what its owner holds;
// one owned by a tenant or by nobody gets none.
func TestEveryUserOwnedBucketGetsItsOwnerPolicy(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	tenantAdmin, _, _, _ := userUpdateFixture(t, s)
	owner := consoleUserOf(t, s, "owner", "", auth.RoleUser)
	// The owner policy holds what its owner holds on the bucket: here, all.
	_, err := s.db.ExecContext(ctx, `INSERT INTO iam_inline_policies (target_type, target_id, name, document, created_at, updated_at)
		VALUES ('user', ?, 'all', '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"*"}]}', 0, 0)`, owner.ID)
	require.NoError(t, err)
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "mine", owner.ID))
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "orphan", ""))
	rec := httptest.NewRecorder()
	s.handleCreateBucket(rec, consoleRequestWith(tenantAdmin, `{"name":"theirs"}`, "s3:*"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, err = s.db.ExecContext(ctx, `DELETE FROM iam_inline_policies WHERE name LIKE 'owner-%'`)
	require.NoError(t, err)
	policies := func(name string) int {
		var n int
		require.NoError(t, s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM iam_inline_policies WHERE name = ?`, name).Scan(&n))
		return n
	}

	s.backfillBucketOwnerPolicies(ctx)
	assert.Equal(t, 1, policies("owner-mine"))
	assert.Zero(t, policies("owner-theirs"), "a tenant's bucket")
	assert.Zero(t, policies("owner-orphan"), "a bucket of nobody")
	s.backfillBucketOwnerPolicies(ctx)
	assert.Equal(t, 1, policies("owner-mine"), "again, the same policy")
}
