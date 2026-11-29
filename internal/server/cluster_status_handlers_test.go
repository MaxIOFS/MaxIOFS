package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The HA sync jobs and scrub runs are shown to global administrators only, as
// lists even when there are none.
func TestHAStatusIsForGlobalAdministrators(t *testing.T) {
	s := newClusterTestNode(t)
	tenantAdmin, _, _, _ := userUpdateFixture(t, s)
	root := consoleUserOf(t, s, "root", "", auth.RoleAdmin)
	for list, handler := range map[string]http.HandlerFunc{"sync_jobs": s.handleGetHASyncJobs, "runs": s.handleGetHAScrubStatus} {
		rec := httptest.NewRecorder()
		handler(rec, consoleRequestWith(tenantAdmin, ""))
		assert.Equal(t, http.StatusForbidden, rec.Code, list)
		answer := consoleData[map[string]any](t, func() *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			handler(rec, consoleRequestWith(root, ""))
			return rec
		}(), http.StatusOK)
		assert.IsType(t, []any{}, answer[list], list)
	}
}

// A peer registers a node it learned of; one it names without an ID or an
// endpoint is refused, and one this node cannot record is a failure.
func TestAPeerRegistersANode(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	_, err := s.clusterManager.InitializeCluster(ctx, "a", "us-east-1", "https://127.0.0.1:18082")
	require.NoError(t, err)
	register := func(body string) int {
		rec := httptest.NewRecorder()
		s.handleRegisterPeerNode(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		return rec.Code
	}
	assert.Equal(t, http.StatusBadRequest, register(`not json`))
	assert.Equal(t, http.StatusBadRequest, register(`{"id":"peer-1"}`))
	assert.Equal(t, http.StatusBadRequest, register(`{"endpoint":"https://10.0.0.2:8082"}`))
	require.Equal(t, http.StatusOK, register(`{"id":"peer-1","name":"east","endpoint":"https://10.0.0.2:8082","api_url":"http://10.0.0.2:8080","region":"us-east-1","priority":5}`))
	node, err := s.clusterManager.GetNode(ctx, "peer-1")
	require.NoError(t, err)
	assert.Equal(t, "east", node.Name)
	assert.Equal(t, "https://10.0.0.2:8082", node.Endpoint)

	_, err = s.db.Exec(`CREATE TRIGGER refuse_peers BEFORE INSERT ON cluster_nodes BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, register(`{"id":"peer-2","endpoint":"https://10.0.0.3:8082"}`))
}

// A node's storage pressure is told by the node's name, its ID without one.
func TestStoragePressureIsToldByTheNodesName(t *testing.T) {
	hub := &NotificationHub{broadcast: make(chan *Notification, 4)}
	s := &Server{notificationHub: hub}
	s.broadcastStoragePressureEvent(cluster.StoragePressureEvent{Kind: "node_storage_pressure", NodeID: "n1", NodeName: "east", UsagePercent: 91, ThresholdPercent: 90})
	s.broadcastStoragePressureEvent(cluster.StoragePressureEvent{Kind: "node_storage_pressure_resolved", NodeID: "n1", UsagePercent: 70})
	s.broadcastStoragePressureEvent(cluster.StoragePressureEvent{Kind: "something_else"})
	pressure, resolved, other := <-hub.broadcast, <-hub.broadcast, <-hub.broadcast
	assert.Equal(t, "node_storage_pressure", pressure.Type)
	assert.Contains(t, pressure.Message, "east crossed the storage-pressure threshold (91.0% ≥ 90.0%)")
	assert.Equal(t, "east", pressure.Data["node_name"])
	assert.Contains(t, resolved.Message, "n1 recovered from storage pressure (now at 70.0%)")
	assert.Equal(t, "something_else", other.Message)
	(&Server{}).broadcastStoragePressureEvent(cluster.StoragePressureEvent{Kind: "node_storage_pressure"})
}
