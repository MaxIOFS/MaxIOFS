package cluster

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// duringUpload runs do once the write has been placed and its data is read.
type duringUpload struct {
	io.Reader
	do func()
}

func (r *duringUpload) Read(p []byte) (int, error) {
	if r.do != nil {
		r.do()
		r.do = nil
	}
	return r.Reader.Read(p)
}

// A node down when a write starts, and back and caught up before its data has
// arrived, is noted as having missed that write.
func TestANodeBackDuringAnUploadMissesIt(t *testing.T) {
	for _, parity := range []bool{false, true} {
		local := newLocalNode(t)
		ctx := context.Background()
		require.NoError(t, local.store.CreateBucket(ctx, &metadata.BucketMetadata{Name: "mirror"}))
		mgr, db, nodes := newClusterWithPeers(t, 2, answering(t, http.StatusOK, nil), answering(t, http.StatusOK, nil))
		require.NoError(t, mgr.SetParity(ctx, parity))
		back := nodes[0].ID
		_, err := db.Exec(`UPDATE cluster_nodes SET health_status = ? WHERE id = ?`, HealthStatusUnavailable, back)
		require.NoError(t, err)

		data := &duringUpload{Reader: strings.NewReader("data"), do: func() {
			require.True(t, missedSince(t, db, back).Valid)
			_, err := db.Exec(`UPDATE cluster_nodes SET health_status = ?, replica_missed_since = NULL WHERE id = ?`, HealthStatusHealthy, back)
			require.NoError(t, err)
		}}
		obj, err := NewHAObjectManager(local.objects, mgr).PutObject(ctx, "mirror", "k", data, http.Header{})
		require.NoError(t, err)
		assert.Equal(t, obj.LastModified.Unix(), missedSince(t, db, back).Int64, "parity %t", parity)
		assert.False(t, missedSince(t, db, nodes[1].ID).Valid, "the node that took it missed nothing")
	}
}

// A catch-up a restart cut short starts anew at the next health check, from
// the earliest write it covered.
func TestARestartResumesACatchUp(t *testing.T) {
	local := newLocalNode(t)
	mgr, db, nodes := newClusterWithPeers(t, 2, answering(t, http.StatusOK, nil), answering(t, http.StatusOK, nil))
	_, err := db.Exec(`UPDATE cluster_nodes SET replica_catchup_since = 100, replica_missed_since = 200 WHERE id = ?`, nodes[0].ID)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	scrubber := NewAntiEntropyScrubber(local.objects, local.buckets, mgr, newFakeRawKV())
	scrubber.Start(ctx)
	defer scrubber.Stop()
	defer cancel()

	var from atomic.Int64
	mgr.OnReplicaBack(func(nodeID string, since time.Time) {
		assert.Equal(t, nodes[0].ID, nodeID)
		from.Store(since.Unix())
	})
	for _, n := range nodes {
		_, err := mgr.CheckNodeHealth(ctx, n.ID)
		require.NoError(t, err)
	}
	assert.EqualValues(t, 100, from.Load())
}

type unlistedObjects struct{ object.Manager }

func (unlistedObjects) ListObjects(context.Context, string, string, string, string, int) (*object.ListObjectsResult, error) {
	return nil, assert.AnError
}

// A cycle that could not list a bucket is not complete: a catch-up is retried.
func TestACycleThatCannotListABucketIsIncomplete(t *testing.T) {
	local := newLocalNode(t)
	ctx := context.Background()
	require.NoError(t, local.store.CreateBucket(ctx, &metadata.BucketMetadata{Name: "u"}))
	mgr, _, _ := newClusterWithPeers(t, 2, answering(t, http.StatusOK, nil))
	assert.True(t, NewAntiEntropyScrubber(local.objects, local.buckets, mgr, newFakeRawKV()).runCycle(ctx, nil, 1))
	assert.False(t, NewAntiEntropyScrubber(unlistedObjects{local.objects}, local.buckets, mgr, newFakeRawKV()).runCycle(ctx, nil, 1))
}
