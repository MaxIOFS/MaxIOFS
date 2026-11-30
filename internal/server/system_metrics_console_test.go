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

// The system's metrics are a global user's: a tenant's user is refused them.
// In a cluster the disk is every node's: this one's as the system gives it,
// the others' as they last reported it.
func TestSystemMetricsAddTheClustersDisk(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	metrics := func(user *auth.User, status int) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		s.handleGetSystemMetrics(rec, consoleRequestWith(user, ""))
		if status != http.StatusOK {
			assert.Equal(t, status, rec.Code)
			return nil
		}
		return consoleData[map[string]any](t, rec, http.StatusOK)
	}

	alone := metrics(admin, http.StatusOK)
	for _, key := range []string{"cpuUsagePercent", "memoryTotalBytes", "diskTotalBytes", "diskUsedBytes", "uptime", "goroutines"} {
		assert.Contains(t, alone, key)
	}
	assert.NotContains(t, alone, "isClusterEnabled", "no cluster")
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "acme", Name: "acme", Status: "active"}))
	metrics(consoleUserOf(t, s, "member", "acme", auth.RoleUser), http.StatusForbidden)

	_, err := s.clusterManager.InitializeCluster(ctx, "a", "us-east-1", "https://127.0.0.1:18082")
	require.NoError(t, err)
	require.NoError(t, s.clusterManager.AddNode(ctx, &cluster.Node{ID: "b", Name: "b", Endpoint: "https://127.0.0.2:8082",
		NodeToken: "t", Priority: 100, Metadata: "{}", ChangedAt: 1}))
	_, err = s.db.Exec(`UPDATE cluster_nodes SET capacity_total = 1000, capacity_used = 400 WHERE id = 'b'`)
	require.NoError(t, err)

	both := metrics(admin, http.StatusOK)
	assert.Equal(t, true, both["isClusterEnabled"])
	assert.EqualValues(t, 2, both["clusterNodeCount"])
	assert.InDelta(t, both["diskTotalBytes"].(float64)+1000, both["clusterDiskTotalBytes"], 0)
	assert.InDelta(t, both["diskUsedBytes"].(float64)+400, both["clusterDiskUsedBytes"], 0)
}
