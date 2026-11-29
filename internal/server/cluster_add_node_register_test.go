package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A node is added only once the cluster records it: a node this node cannot
// record is not sent its join, and the answer is a failure.
func TestANodeNotRecordedIsNotAdded(t *testing.T) {
	a := newClusterTestNode(t)
	b := newClusterTestNodeWith(t, func(c *config.Config) { c.ClusterListen = "127.0.0.1:0" })
	consoleB := httptest.NewServer(b.consoleRouter)
	t.Cleanup(consoleB.Close)
	code := openJoinCodeOn(t, b)
	_, err := a.clusterManager.InitializeCluster(context.Background(), "a", "us-east-1", "https://127.0.0.1:18082")
	require.NoError(t, err)
	_, err = a.db.Exec(`CREATE TRIGGER refuse_new_nodes BEFORE INSERT ON cluster_nodes BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	require.NoError(t, err)

	w := addNodeWithCode(t, a, consoleB.URL, code)
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "record")
	assert.False(t, b.clusterManager.IsClusterEnabled(), "the join is not started")
}
