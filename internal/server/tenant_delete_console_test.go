package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A tenant is deleted by a global administrator only. One with buckets is
// deleted only when forced, and nothing of it goes until then; forced, its
// buckets go with it.
func TestATenantWithBucketsGoesOnlyWhenForced(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "acme", Name: "acme", Status: "active"}))
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "acme", "docs", ""))
	tenantAdmin := consoleUserOf(t, s, "acme-admin", "acme", auth.RoleTenantAdmin)
	remove := func(user *auth.User, id, query string) int {
		t.Helper()
		req := mux.SetURLVars(consoleRequestWith(user, ""), map[string]string{"tenant": id})
		req.URL.RawQuery = query
		rec := httptest.NewRecorder()
		s.handleDeleteTenant(rec, req)
		return rec.Code
	}
	tenantThere := func() bool {
		_, err := s.authManager.GetTenant(ctx, "acme")
		return err == nil
	}

	assert.Equal(t, http.StatusForbidden, remove(tenantAdmin, "acme", "force=true"), "a tenant's administrator")
	assert.Equal(t, http.StatusNotFound, remove(admin, "nowhere", ""))
	assert.Equal(t, http.StatusConflict, remove(admin, "acme", ""), "it has a bucket")
	assert.True(t, tenantThere(), "nothing went")
	_, err := s.bucketManager.GetBucketInfo(ctx, "acme", "docs")
	assert.NoError(t, err)

	assert.Equal(t, http.StatusNoContent, remove(admin, "acme", "force=true"))
	assert.False(t, tenantThere())
	_, err = s.bucketManager.GetBucketInfo(ctx, "acme", "docs")
	assert.Error(t, err, "its bucket went with it")
}
