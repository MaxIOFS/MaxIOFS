package cluster

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A key turned off on another node and on again here is sent, though this node
// last sent it on: the other node has it off.
func TestAKeyTurnedOnAgainIsSent(t *testing.T) {
	var sent atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		sent.Add(1)
	}))
	t.Cleanup(peer.Close)
	mgr, _, _ := newClusterWithPeers(t, 1, peer)
	ctx := context.Background()
	sync := NewAccessKeySyncManager(mgr.db, mgr)
	localID, err := mgr.GetLocalNodeID(ctx)
	require.NoError(t, err)
	node := &Node{ID: "peer", Endpoint: peer.URL}
	key := &AccessKeyData{AccessKeyID: "K", SecretAccessKey: "s", UserID: "u", Status: "active", CreatedAt: 1, UpdatedAt: 1}

	require.NoError(t, sync.syncAccessKeyToNode(ctx, key, node, localID))
	require.NoError(t, sync.syncAccessKeyToNode(ctx, key, node, localID))
	require.EqualValues(t, 1, sent.Load())
	key.UpdatedAt = 3
	require.NoError(t, sync.syncAccessKeyToNode(ctx, key, node, localID))
	assert.EqualValues(t, 2, sent.Load())
}
