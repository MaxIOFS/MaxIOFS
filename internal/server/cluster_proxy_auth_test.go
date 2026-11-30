package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An S3 request another node forwards is served as the user it names when it
// is signed with the cluster token. One signed with another token loses the
// headers that claim it and is a request without credentials. With STS
// credentials it is served as their session's user, and refused when that is
// not the user named.
func TestAForwardedRequestIsTheUserItNamesOnlyWhenSigned(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	_, err := s.clusterManager.InitializeCluster(ctx, "a", "us-east-1", "https://127.0.0.1:18082")
	require.NoError(t, err)
	clusterCfg, err := s.clusterManager.GetConfig(ctx)
	require.NoError(t, err)
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "shared", admin.ID))
	require.NoError(t, s.authManager.CreateUser(ctx, &auth.User{ID: "other", Username: "other", Status: auth.UserStatusActive,
		Roles: []string{auth.RoleUser}}))
	forwarded := func(token string, sts *auth.STSSession) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/shared", nil)
		req.Header.Set("X-MaxIOFS-Proxied", "true")
		req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD") // an S3 request, as the client sent it
		if sts != nil {
			// The node that forwards it authorized the session: it signs its key.
			req.Header.Set("X-Amz-Security-Token", sts.SessionToken)
			authorized := httptest.NewRequest(http.MethodGet, "/shared", nil)
			_, err := s.authManager.AuthorizeSTSRequest(ctx, sts.TempAccessKeyID, sts.SessionToken, authorized)
			require.NoError(t, err)
			req = req.WithContext(authorized.Context())
		}
		cluster.AddClusterProxyHeaders(req, "node-b", token, admin.ID, "", auth.RoleAdmin)
		req = req.WithContext(context.Background()) // what reaches this node is the headers
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, req)
		return rec.Code
	}

	assert.Equal(t, http.StatusOK, forwarded(clusterCfg.ClusterToken, nil), "signed with the cluster token")
	assert.Equal(t, http.StatusForbidden, forwarded("another-token", nil), "signed with another token")

	own, err := s.authManager.IssueSTSSession(ctx, admin.ID, 0, "")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, forwarded(clusterCfg.ClusterToken, own), "the user's own session")
	others, err := s.authManager.IssueSTSSession(ctx, "other", 0, "")
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, forwarded(clusterCfg.ClusterToken, others), "another user's session")
}
