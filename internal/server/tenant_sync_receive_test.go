package server

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A tenant another node sends is stored when it is new here or changed later
// than this node's copy; an older copy changes nothing. One with the name of a
// tenant here under another ID is refused, and the tenant here keeps its ID
// and what it holds.
func TestASyncedTenantIsStoredByItsTimes(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	send := func(body map[string]any) int {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/internal/cluster/tenant-sync", strings.NewReader(string(raw)))
		req = req.WithContext(context.WithValue(req.Context(), "cluster_node_id", "node-b"))
		rec := httptest.NewRecorder()
		s.handleReceiveTenantSync(rec, req)
		return rec.Code
	}
	displayName := func(id string) string {
		t.Helper()
		tenant, err := s.authManager.GetTenant(ctx, id)
		require.NoError(t, err)
		return tenant.DisplayName
	}
	acme := map[string]any{"id": "t-1", "name": "acme", "display_name": "Acme", "status": "active",
		"max_buckets": 5, "created_at": 100, "updated_at": 200}
	changed := func(display string, updatedAt int) map[string]any {
		body := maps.Clone(acme)
		body["display_name"], body["updated_at"] = display, updatedAt
		return body
	}

	require.Equal(t, http.StatusOK, send(acme))
	assert.Equal(t, "Acme", displayName("t-1"), "new here")
	require.Equal(t, http.StatusOK, send(changed("Acme Old", 150)))
	assert.Equal(t, "Acme", displayName("t-1"), "an older copy changes nothing")
	require.Equal(t, http.StatusOK, send(changed("Acme Corp", 300)))
	assert.Equal(t, "Acme Corp", displayName("t-1"), "a later one")

	require.NoError(t, s.bucketManager.CreateBucket(ctx, "t-1", "docs", ""))
	clash := changed("Other Acme", 400)
	clash["id"] = "t-2"
	assert.Equal(t, http.StatusInternalServerError, send(clash), "the name of a tenant here, under another ID")
	assert.Equal(t, "Acme Corp", displayName("t-1"), "the tenant here keeps its ID")
	_, err := s.authManager.GetTenant(ctx, "t-2")
	assert.Error(t, err)
	_, err = s.bucketManager.GetBucketInfo(ctx, "t-1", "docs")
	assert.NoError(t, err, "and its bucket")
}
