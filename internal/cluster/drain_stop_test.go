package cluster

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A drained node stopped before it has moved all its writes is not drained: it
// still holds data, and goes on when it starts again.
func TestADrainedNodeStoppedHalfwayStaysInService(t *testing.T) {
	local := newLocalNode(t)
	ctx := context.Background()
	for _, b := range []string{"one", "two"} {
		require.NoError(t, local.store.CreateBucket(ctx, &metadata.BucketMetadata{Name: b}))
	}
	var worker *HASyncWorker
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if worker != nil && r.Method == http.MethodPut {
			go worker.Stop()
			<-worker.Stopped()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(peer.Close)
	mgr, _, _ := newClusterWithPeers(t, 1, peer)
	ha := NewHAObjectManager(local.objects, mgr)
	for _, b := range []string{"one", "two"} {
		_, err := ha.PutObject(ctx, b, "k", strings.NewReader("data"), http.Header{})
		require.NoError(t, err)
	}
	localID, err := mgr.GetLocalNodeID(ctx)
	require.NoError(t, err)
	require.NoError(t, mgr.setDrained(ctx, mgr.db, localID))

	worker = NewHASyncWorker(ha, local.buckets, mgr, local.store)
	err = worker.RepairPlacement(ctx)
	assert.ErrorIs(t, err, errWorkerStopped)
	assert.False(t, mgr.LocalDrainDone(ctx), "it still holds the write of the other bucket")
}
// Placing the writes held here is not taken as done when a stop cuts it short.
func TestPlacingTheWritesStoppedHalfwayIsNotDone(t *testing.T) {
	local := newLocalNode(t)
	ctx := context.Background()
	require.NoError(t, local.store.CreateBucket(ctx, &metadata.BucketMetadata{Name: "one"}))
	_, err := local.objects.PutObject(ctx, "one", "k", strings.NewReader("data"), http.Header{})
	require.NoError(t, err)
	mgr, _, _ := newClusterWithPeers(t, 1, answering(t, http.StatusOK, nil))

	worker := NewHASyncWorker(NewHAObjectManager(local.objects, mgr), local.buckets, mgr, local.store)
	worker.Stop()
	require.ErrorIs(t, worker.PlaceWrites(ctx), errWorkerStopped)
	placed, err := mgr.writesPlaced(ctx)
	require.NoError(t, err)
	assert.False(t, placed)
}
