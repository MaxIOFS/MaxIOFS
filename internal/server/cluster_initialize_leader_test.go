package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The node that creates a cluster is its coordinator from that moment: a
// change made right after is made, never sent to a coordinator still to be
// chosen.
func TestTheNodeThatCreatesAClusterCoordinatesIt(t *testing.T) {
	s := newClusterTestNode(t)
	req := asGlobalAdmin(httptest.NewRequest(http.MethodPost, "/api/v1/cluster/initialize",
		strings.NewReader(`{"node_name":"a","region":"us-east-1","node_address":"127.0.0.1"}`)), nil)
	rec := httptest.NewRecorder()
	s.handleInitializeCluster(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.True(t, s.leaderMgr.IsLeader(), "the coordinator at once")
	w := httptest.NewRecorder()
	assert.True(t, s.requireCoordinator(w, httptest.NewRequest(http.MethodPost, "/api/v1/tenants", nil)), w.Body.String())
}
