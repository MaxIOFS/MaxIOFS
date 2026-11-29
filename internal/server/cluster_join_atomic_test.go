package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"testing"

	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/maxiofs/maxiofs/internal/kek"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A node refuses a join it cannot finish before it writes a thing: one whose
// cluster key clashes with a key of its own leaves it in no cluster, free to
// be joined.
func TestAJoinThatCannotFinishWritesNothing(t *testing.T) {
	ctx := context.Background()
	a := newClusterTestNode(t)
	b := newClusterTestNodeWith(t, func(c *config.Config) { c.ClusterListen = "127.0.0.1:0" })
	_, err := a.clusterManager.InitializeCluster(ctx, "a", "us-east-1", "https://127.0.0.1:18082")
	require.NoError(t, err)
	pkg, _, err := a.joinPackageFor(ctx, addNodeRequest{endpoint: "http://127.0.0.1:1", name: "b"})
	require.NoError(t, err)
	other := make([]byte, 32)
	_, err = rand.Read(other)
	require.NoError(t, err)
	pkg.EncryptionKeys = []kek.KeyRecord{{Version: 1, KeyHex: hex.EncodeToString(other), IsCurrent: true}}

	w := sealedJoin(t, b, openJoinCodeOn(t, b), pkg)
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.False(t, b.clusterManager.IsClusterEnabled(), "in no cluster")
	var rows int
	require.NoError(t, b.db.QueryRow(`SELECT COUNT(*) FROM cluster_config`).Scan(&rows))
	assert.Zero(t, rows, "nothing written")
}

// A join undone leaves the node in no cluster, and it joins anew.
func TestAJoinUndoneLeavesTheNodeFreeToJoin(t *testing.T) {
	ctx := context.Background()
	a := newClusterTestNode(t)
	b := newClusterTestNodeWith(t, func(c *config.Config) { c.ClusterListen = "127.0.0.1:0" })
	_, err := a.clusterManager.InitializeCluster(ctx, "a", "us-east-1", "https://127.0.0.1:18082")
	require.NoError(t, err)
	pkg, _, err := a.joinPackageFor(ctx, addNodeRequest{endpoint: "http://127.0.0.1:1", name: "b"})
	require.NoError(t, err)
	require.NoError(t, b.clusterManager.CheckJoinPackage(&pkg))
	require.NoError(t, b.clusterManager.AcceptClusterJoin(ctx, &pkg))
	require.True(t, b.clusterManager.IsClusterEnabled())
	require.NoError(t, b.clusterManager.UndoJoin(ctx))
	assert.False(t, b.clusterManager.IsClusterEnabled())

	again, _, err := a.joinPackageFor(ctx, addNodeRequest{endpoint: "http://127.0.0.1:1", name: "b"})
	require.NoError(t, err)
	require.NoError(t, b.clusterManager.AcceptClusterJoin(ctx, &again))
	assert.True(t, b.clusterManager.IsClusterEnabled())
	var rows int
	require.NoError(t, b.db.QueryRow(`SELECT COUNT(*) FROM cluster_config`).Scan(&rows))
	assert.Equal(t, 1, rows, "one configuration")
	pkg.CAKeyPEM = "not a key"
	assert.Error(t, b.clusterManager.CheckJoinPackage(&pkg), "a package that makes no certificate")
}
