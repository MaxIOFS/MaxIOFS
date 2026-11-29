package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A synced tenant, identity provider or group mapping is stored when this node
// has none, and replaces this node's only when it changed later; a tenant's
// usage is this node's own.
func TestASyncedEntityTakesTheLaterChange(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	receive := func(handler http.HandlerFunc, body string) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), "cluster_node_id", "peer"))
		rec := httptest.NewRecorder()
		handler(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	value := func(query string) string {
		var v string
		require.NoError(t, s.db.QueryRowContext(ctx, query).Scan(&v))
		return v
	}
	tenant := func(display string, updated string) string {
		return `{"id":"t-sync","name":"sync","display_name":"` + display + `","status":"active","max_storage_bytes":100,"current_storage_bytes":99,"created_at":1,"updated_at":` + updated + `}`
	}
	receive(s.handleReceiveTenantSync, tenant("First", "10"))
	assert.Equal(t, "First", value(`SELECT display_name FROM tenants WHERE id = 't-sync'`))
	assert.Equal(t, "0", value(`SELECT current_storage_bytes FROM tenants WHERE id = 't-sync'`), "usage is this node's")
	_, err := s.db.ExecContext(ctx, `UPDATE tenants SET current_storage_bytes = 7 WHERE id = 't-sync'`)
	require.NoError(t, err)
	receive(s.handleReceiveTenantSync, tenant("Older", "5"))
	receive(s.handleReceiveTenantSync, tenant("Same", "10"))
	assert.Equal(t, "First", value(`SELECT display_name FROM tenants WHERE id = 't-sync'`), "an older or equal change loses")
	receive(s.handleReceiveTenantSync, tenant("Later", "20"))
	assert.Equal(t, "Later", value(`SELECT display_name FROM tenants WHERE id = 't-sync'`))
	assert.Equal(t, "7", value(`SELECT current_storage_bytes FROM tenants WHERE id = 't-sync'`), "usage kept")

	provider := func(name, updated string) string {
		return `{"id":"idp-sync","name":"` + name + `","type":"oauth2","status":"active","config":"{}","created_by":"peer","created_at":1,"updated_at":` + updated + `}`
	}
	receive(s.handleReceiveIDPProviderSync, provider("first", "10"))
	receive(s.handleReceiveIDPProviderSync, provider("older", "5"))
	assert.Equal(t, "first", value(`SELECT name FROM identity_providers WHERE id = 'idp-sync'`))
	receive(s.handleReceiveIDPProviderSync, provider("later", "20"))
	assert.Equal(t, "later", value(`SELECT name FROM identity_providers WHERE id = 'idp-sync'`))
	assert.Equal(t, "peer", value(`SELECT created_by FROM identity_providers WHERE id = 'idp-sync'`))

	mapping := func(role, updated string) string {
		return `{"id":"map-sync","provider_id":"idp-sync","external_group":"g","external_group_name":"G","role":"` + role + `","auto_sync":true,"created_at":1,"updated_at":` + updated + `}`
	}
	receive(s.handleReceiveGroupMappingSync, mapping("user", "10"))
	receive(s.handleReceiveGroupMappingSync, mapping("admin", "5"))
	assert.Equal(t, "user", value(`SELECT role FROM idp_group_mappings WHERE id = 'map-sync'`))
	receive(s.handleReceiveGroupMappingSync, mapping("readonly", "20"))
	assert.Equal(t, "readonly", value(`SELECT role FROM idp_group_mappings WHERE id = 'map-sync'`))
}
