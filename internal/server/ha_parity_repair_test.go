package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/erasure"
	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// repairAll runs the repair of the copies and shards on every node.
func (c *haCluster) repairAll(t *testing.T) {
	t.Helper()
	for _, n := range c.nodes {
		n.haSyncWorker.StartRepair(context.Background())
	}
}

// eventuallySharded waits until every node names the shards of a write cut by
// layout and their holders hold them.
func eventuallySharded(t *testing.T, c *haCluster, bucketName, key string, layout erasure.Layout) []string {
	t.Helper()
	require.Eventually(t, func() bool {
		var locations []string
		for _, n := range c.nodes {
			e, err := n.metadataStore.GetObject(context.Background(), bucketName, key)
			if err != nil || e.ECData != layout.Data || e.ECParity != layout.Parity {
				return false
			}
			if locations == nil {
				locations = e.Locations
			}
			if !slices.Equal(locations, e.Locations) {
				return false
			}
		}
		for i, id := range locations {
			holder := c.byID(id)
			if holder == nil || !slices.Equal([]int{i}, holder.shardsHeld(t, bucketName, key, "")) {
				return false
			}
		}
		return true
	}, 20*time.Second, 100*time.Millisecond)
	return assertSharded(t, c, bucketName, key, "", layout)
}

// Turning parity on cuts the writes kept in whole copies in shards; turning it
// off joins them in whole copies again.
func TestTurningParityOnAndOffCutsAndJoinsTheWrites(t *testing.T) {
	c := newHACluster(t, 3, 2)
	ctx := context.Background()
	require.NoError(t, c.nodes[0].bucketManager.CreateBucket(ctx, "", "turn", routingAdminID))
	data := payload(400000)
	_, err := c.nodes[1].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("turn"), Key: aws.String("k"), Body: bytes.NewReader(data)})
	require.NoError(t, err)
	require.Len(t, c.nodes[0].entry(t, "turn", "k").Locations, 2)

	for _, n := range c.nodes {
		require.NoError(t, n.clusterManager.SetParity(ctx, true))
	}
	c.repairAll(t)
	eventuallySharded(t, c, "turn", "k", erasure.Layout{Data: 2, Parity: 1, Block: erasure.DefaultBlock})
	for _, n := range c.nodes {
		assert.True(t, bytes.Equal(data, getBytes(t, n.s3, "turn", "k")))
	}

	for _, n := range c.nodes {
		require.NoError(t, n.clusterManager.SetParity(ctx, false))
		require.NoError(t, n.clusterManager.SetReplicationFactor(ctx, 2))
	}
	c.repairAll(t)
	require.Eventually(t, func() bool {
		holders := 0
		for _, n := range c.nodes {
			e := n.entry(t, "turn", "k")
			if e.ECData != 0 || len(e.Locations) != 2 || len(n.shardsHeld(t, "turn", "k", "")) != 0 {
				return false
			}
			if n.holds(t, "turn", "k", "") {
				holders++
			}
		}
		return holders == 2
	}, 20*time.Second, 100*time.Millisecond)
	for _, n := range c.nodes {
		assert.True(t, bytes.Equal(data, getBytes(t, n.s3, "turn", "k")))
	}
}

// A node that missed the change of a write's placement reads the write: the
// nodes of the new placement dropped the data its entry names, and it takes
// the placement from them.
func TestANodeThatMissedAPlacementReadsTheWrite(t *testing.T) {
	c := newHACluster(t, 3, 2)
	ctx := context.Background()
	require.NoError(t, c.nodes[0].bucketManager.CreateBucket(ctx, "", "missed", routingAdminID))
	data := payload(400000)
	_, err := c.nodes[0].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("missed"), Key: aws.String("k"), Body: bytes.NewReader(data)})
	require.NoError(t, err)
	holders := c.nodes[0].entry(t, "missed", "k").Locations
	require.Len(t, holders, 2)
	var reader *haNode
	for _, n := range c.nodes {
		if !slices.Contains(holders, n.id) {
			reader = n
		}
	}
	require.NotNil(t, reader)

	reader.refuseMetadataOps.Store(true)
	for _, n := range c.nodes {
		require.NoError(t, n.clusterManager.SetParity(ctx, true))
	}
	c.repairAll(t)
	require.Eventually(t, func() bool {
		for _, id := range holders {
			if c.byID(id).entry(t, "missed", "k").ECData == 0 {
				return false
			}
		}
		return true
	}, 20*time.Second, 100*time.Millisecond)
	require.Zero(t, reader.entry(t, "missed", "k").ECData, "the reader missed the placement")
	reader.refuseMetadataOps.Store(false)

	assert.True(t, bytes.Equal(data, getBytes(t, reader.s3, "missed", "k")))
	assert.NotZero(t, reader.entry(t, "missed", "k").ECData, "and took it")
}

// fourWithASpare is four nodes with parity and a write cut over three of
// them, the fourth drained while it was made (it took the entry only), then
// taking data again.
func fourWithASpare(t *testing.T) (c *haCluster, spare *haNode, locations []string, data []byte) {
	t.Helper()
	c = newParityCluster(t, 4, "spare")
	spare = c.nodes[3]
	setDrained := func(drained int) {
		for _, n := range c.except(spare) {
			_, err := n.db.Exec(`UPDATE cluster_nodes SET drained = ? WHERE id = ?`, drained, spare.id)
			require.NoError(t, err)
		}
	}
	setDrained(1)
	data = payload(500000)
	_, err := c.nodes[0].s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String("spare"), Key: aws.String("k"), Body: bytes.NewReader(data)})
	require.NoError(t, err)
	setDrained(0)
	locations = c.nodes[0].entry(t, "spare", "k").Locations
	require.Len(t, locations, 3)
	require.NotContains(t, locations, spare.id)
	return c, spare, locations, data
}

// The shard of a removed node is made again from the others on a node that
// holds none of the write, at the same index.
func TestTheShardOfARemovedNodeIsMadeAgain(t *testing.T) {
	c, spare, locations, data := fourWithASpare(t)
	ctx := context.Background()
	gone := c.byID(locations[1])
	for _, n := range c.except(gone) {
		require.NoError(t, n.clusterManager.RemoveNode(ctx, gone.id))
	}
	rest := &haCluster{nodes: c.except(gone)}
	rest.repairAll(t)
	moved := eventuallySharded(t, rest, "spare", "k", erasure.Layout{Data: 2, Parity: 1, Block: erasure.DefaultBlock})
	assert.Equal(t, []string{locations[0], spare.id, locations[2]}, moved)

	rest.byID(locations[0]).down.Store(true)
	assert.True(t, bytes.Equal(data, getBytes(t, spare.s3, "spare", "k")), "read with the rebuilt shard")
}

// A drained node that repairs its write's shards keeps its own while no node
// can take it, and is not empty; once a node takes it, it is.
func TestADrainedNodeKeepsAShardNoNodeCouldTake(t *testing.T) {
	c, spare, locations, _ := fourWithASpare(t)
	ctx := context.Background()
	drained := c.byID(slices.Min(locations)) // the first holder repairs
	for _, n := range c.nodes {
		_, err := n.db.Exec(`UPDATE cluster_nodes SET drained = 1 WHERE id = ?`, drained.id)
		require.NoError(t, err)
	}
	held := drained.shardsHeld(t, "spare", "k", "")
	require.Len(t, held, 1)

	before := drained.entry(t, "spare", "k")
	spare.down.Store(true)
	assert.Error(t, drained.haSyncWorker.RepairPlacement(ctx))
	assert.Equal(t, held, drained.shardsHeld(t, "spare", "k", ""))
	after := drained.entry(t, "spare", "k")
	assert.Equal(t, before.Locations, after.Locations)
	assert.Equal(t, before.LocationsGen, after.LocationsGen, "nothing moved, nothing recorded")
	assert.False(t, drained.clusterManager.LocalDrainDone(ctx))
	progress := drained.haSyncWorker.DrainProgress()
	require.NotNil(t, progress)
	assert.Equal(t, progress.TotalObjects, progress.RemainingObjects, "the progress counts nothing moved")

	spare.down.Store(false)
	require.NoError(t, drained.haSyncWorker.RepairPlacement(ctx))
	assert.Equal(t, held, spare.shardsHeld(t, "spare", "k", ""))
	assert.True(t, drained.clusterManager.LocalDrainDone(ctx))
}

// A drained node's shard is moved to a node holding none of the write before
// the drained node leaves service.
func TestADrainedNodesShardIsMoved(t *testing.T) {
	c, spare, locations, data := fourWithASpare(t)
	ctx := context.Background()
	drained := c.byID(locations[2])
	w := httptest.NewRecorder()
	drained.handleDrainClusterNode(w, asGlobalAdmin(httptest.NewRequest(http.MethodPost, "/api/v1/cluster/nodes/"+drained.id+"/drain", nil),
		map[string]string{"nodeId": drained.id}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Eventually(t, func() bool {
		for _, n := range c.nodes {
			n.deadNodeReconciler.ApplyDrains(ctx)
		}
		return drained.clusterManager.LocalDrainDone(ctx)
	}, 20*time.Second, 100*time.Millisecond, "the drained node ends empty")
	for _, n := range c.nodes {
		require.Eventually(t, func() bool {
			return slices.Equal([]string{locations[0], locations[1], spare.id}, n.entry(t, "spare", "k").Locations)
		}, 20*time.Second, 100*time.Millisecond)
	}
	assert.Equal(t, []int{2}, spare.shardsHeld(t, "spare", "k", ""))
	assert.Empty(t, drained.shardsHeld(t, "spare", "k", ""))
	c.byID(locations[0]).down.Store(true)
	assert.True(t, bytes.Equal(data, getBytes(t, spare.s3, "spare", "k")))
}

// A fifth node holding data raises the parity of the writes cut over four:
// they are cut again with two parity shards, and read with two nodes down.
func TestAFifthNodeRaisesTheParity(t *testing.T) {
	c := newParityCluster(t, 5, "grow")
	ctx := context.Background()
	fifth := c.nodes[4]
	// Drained, it holds no data and is sent every entry.
	for _, n := range c.except(fifth) {
		_, err := n.db.Exec(`UPDATE cluster_nodes SET drained = 1 WHERE id = ?`, fifth.id)
		require.NoError(t, err)
	}
	data := payload(600000)
	_, err := c.nodes[0].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("grow"), Key: aws.String("k"), Body: bytes.NewReader(data)})
	require.NoError(t, err)
	before := c.nodes[0].entry(t, "grow", "k")
	require.Equal(t, [2]int{3, 1}, [2]int{before.ECData, before.ECParity})

	for _, n := range c.except(fifth) {
		_, err := n.db.Exec(`UPDATE cluster_nodes SET drained = 0 WHERE id = ?`, fifth.id)
		require.NoError(t, err)
	}
	c.repairAll(t)
	locations := eventuallySharded(t, c, "grow", "k", erasure.Layout{Data: 3, Parity: 2, Block: erasure.DefaultBlock})
	for i, id := range before.Locations {
		assert.NotEqual(t, id, locations[i], "no node keeps the index it held: shard %d", i)
	}
	c.byID(locations[0]).down.Store(true)
	c.byID(locations[3]).down.Store(true)
	assert.True(t, bytes.Equal(data, getBytes(t, c.byID(locations[4]).s3, "grow", "k")))
}

// A shard a node lost is made again by the first of the write's other holders
// when it compares the key with that node.
func TestALostShardIsMadeAgain(t *testing.T) {
	c := newParityCluster(t, 3, "lost")
	ctx := context.Background()
	data := payload(300000)
	_, err := c.nodes[0].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("lost"), Key: aws.String("k"), Body: bytes.NewReader(data)})
	require.NoError(t, err)
	locations := assertSharded(t, c, "lost", "k", "", erasure.Layout{Data: 2, Parity: 1, Block: erasure.DefaultBlock})
	loser := c.byID(locations[1])
	require.NoError(t, loser.storageBackend.Delete(ctx, storage.ObjectRef{Bucket: "lost", Key: "k"}.ShardOf(1)))
	require.Empty(t, loser.shardsHeld(t, "lost", "k", ""))

	for _, n := range c.except(loser) {
		startScrubber(t, n.Server)
		n.antiEntropyScrubber.CatchUp(loser.id, time.Unix(1, 0))
	}
	require.Eventually(t, func() bool {
		return slices.Equal([]int{1}, loser.shardsHeld(t, "lost", "k", ""))
	}, 20*time.Second, 100*time.Millisecond)
	c.byID(locations[0]).down.Store(true)
	assert.True(t, bytes.Equal(data, getBytes(t, loser.s3, "lost", "k")))
}

// A node that did not take its shard during a write is given it when it is
// caught up.
func TestAShardMissedDuringAWriteIsMadeOnCatchUp(t *testing.T) {
	c := newParityCluster(t, 5, "missed")
	ctx := context.Background()
	missing := c.nodes[3]
	missing.refuseShards.Store(true)
	_, err := c.nodes[0].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("missed"), Key: aws.String("k"), Body: bytes.NewReader(payload(200000))})
	require.NoError(t, err)
	index := slices.Index(c.nodes[0].entry(t, "missed", "k").Locations, missing.id)
	require.GreaterOrEqual(t, index, 0)
	missing.refuseShards.Store(false)

	for _, n := range c.except(missing) {
		_, err := n.db.Exec(`UPDATE cluster_nodes SET health_status = ? WHERE id = ?`, cluster.HealthStatusHealthy, missing.id)
		require.NoError(t, err)
		startScrubber(t, n.Server)
		n.antiEntropyScrubber.CatchUp(missing.id, time.Unix(1, 0))
	}
	require.Eventually(t, func() bool {
		return slices.Equal([]int{index}, missing.shardsHeld(t, "missed", "k", ""))
	}, 20*time.Second, 100*time.Millisecond)
}

// A node that leaves the cluster drops the writes cut in shards, which its
// shard alone cannot serve, and keeps those it holds whole.
func TestANodeThatLeavesDropsItsShards(t *testing.T) {
	c := newParityCluster(t, 3, "leave")
	ctx := context.Background()
	leaving := c.nodes[2]
	_, err := c.nodes[0].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("leave"), Key: aws.String("cut"), Body: bytes.NewReader(payload(100000))})
	require.NoError(t, err)
	require.NotEmpty(t, leaving.shardsHeld(t, "leave", "cut", ""))

	w := httptest.NewRecorder()
	leaving.handleLeaveCluster(w, asGlobalAdmin(httptest.NewRequest(http.MethodPost, "/api/v1/cluster/leave", nil), nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Eventually(t, func() bool {
		_, err := leaving.metadataStore.GetObject(ctx, "leave", "cut")
		return err != nil && len(leaving.shardsHeld(t, "leave", "cut", "")) == 0
	}, 15*time.Second, 50*time.Millisecond)
}

// A drained node's shard is copied from it: it moves with another holder
// down, when the others are too few to make it again. The holder down is not
// the one that repairs the write, the first of its living holders by ID.
func TestADrainedNodesShardIsCopiedWithAnotherNodeDown(t *testing.T) {
	c, spare, locations, data := fourWithASpare(t)
	ctx := context.Background()
	drained, away := c.byID(locations[2]), c.byID(locations[0])
	if away.id == slices.Min(locations) {
		away = c.byID(locations[1])
	}
	away.down.Store(true)
	w := httptest.NewRecorder()
	drained.handleDrainClusterNode(w, asGlobalAdmin(httptest.NewRequest(http.MethodPost, "/api/v1/cluster/nodes/"+drained.id+"/drain", nil),
		map[string]string{"nodeId": drained.id}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Eventually(t, func() bool {
		for _, n := range c.except(away) {
			n.deadNodeReconciler.ApplyDrains(ctx)
		}
		return slices.Equal([]int{2}, spare.shardsHeld(t, "spare", "k", ""))
	}, 20*time.Second, 100*time.Millisecond)
	away.down.Store(false)
	require.Eventually(t, func() bool {
		return slices.Equal([]string{locations[0], locations[1], spare.id}, spare.entry(t, "spare", "k").Locations)
	}, 20*time.Second, 100*time.Millisecond)
	c.byID(locations[0]).down.Store(true)
	assert.True(t, bytes.Equal(data, getBytes(t, spare.s3, "spare", "k")))
	layout := erasure.Layout{Data: 2, Parity: 1, Block: erasure.DefaultBlock}
	progress := drained.haSyncWorker.DrainProgress()
	require.NotNil(t, progress)
	assert.EqualValues(t, layout.ShardSize(int64(len(data))), progress.TotalBytes, "the drained node held one shard")
}

// One node makes a lost shard again, whichever nodes compare the key.
func TestALostShardIsMadeByOneNode(t *testing.T) {
	c := newParityCluster(t, 4, "lost")
	ctx := context.Background()
	_, err := c.nodes[0].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("lost"), Key: aws.String("k"), Body: bytes.NewReader(payload(300000))})
	require.NoError(t, err)
	locations := c.nodes[0].entry(t, "lost", "k").Locations
	loser := c.byID(locations[0])
	require.NoError(t, loser.storageBackend.Delete(ctx, storage.ObjectRef{Bucket: "lost", Key: "k"}.ShardOf(0)))
	taken := loser.shards.Load()
	others := c.except(loser)
	for _, n := range others {
		startScrubber(t, n.Server)
	}
	before := make([]int, len(others))
	for i, n := range others {
		before[i] = n.scrubRuns(t)
		n.antiEntropyScrubber.CatchUp(loser.id, time.Unix(1, 0))
	}
	require.Eventually(t, func() bool {
		for i, n := range others {
			if n.scrubRuns(t) <= before[i] {
				return false
			}
		}
		return true
	}, 20*time.Second, 100*time.Millisecond)
	assert.Equal(t, []int{0}, loser.shardsHeld(t, "lost", "k", ""))
	assert.EqualValues(t, 1, loser.shards.Load()-taken, "made once")
}

// A node that took neither the shard nor the entry of a write is sent the
// entry and given the shard in one catch-up.
func TestANodeThatMissedAWriteInShardsIsSentBoth(t *testing.T) {
	c := newParityCluster(t, 5, "missed")
	ctx := context.Background()
	missing := c.nodes[3]
	missing.refuseShards.Store(true)
	missing.refuseEntries.Store(true)
	_, err := c.nodes[0].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("missed"), Key: aws.String("k"), Body: bytes.NewReader(payload(200000))})
	require.NoError(t, err)
	index := slices.Index(c.nodes[0].entry(t, "missed", "k").Locations, missing.id)
	require.GreaterOrEqual(t, index, 0)
	_, err = missing.metadataStore.GetObject(ctx, "missed", "k")
	require.Error(t, err)
	missing.refuseShards.Store(false)
	missing.refuseEntries.Store(false)

	for _, n := range c.except(missing) {
		_, err := n.db.Exec(`UPDATE cluster_nodes SET health_status = ? WHERE id = ?`, cluster.HealthStatusHealthy, missing.id)
		require.NoError(t, err)
		startScrubber(t, n.Server)
		n.antiEntropyScrubber.CatchUp(missing.id, time.Unix(1, 0))
	}
	require.Eventually(t, func() bool {
		_, err := missing.metadataStore.GetObject(ctx, "missed", "k")
		return err == nil && slices.Equal([]int{index}, missing.shardsHeld(t, "missed", "k", ""))
	}, 20*time.Second, 100*time.Millisecond)
}

// The node that makes the shards of a write again, catching up a node that
// took neither the shard nor the entry before any other node sends it the
// entry, sends the entry and makes the shard.
func TestTheNodeThatMakesTheShardSendsTheEntryAndTheShard(t *testing.T) {
	c := newParityCluster(t, 5, "missed")
	ctx := context.Background()
	missing := c.nodes[3]
	missing.refuseShards.Store(true)
	missing.refuseEntries.Store(true)
	_, err := c.nodes[0].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("missed"), Key: aws.String("k"), Body: bytes.NewReader(payload(200000))})
	require.NoError(t, err)
	index := slices.Index(c.nodes[0].entry(t, "missed", "k").Locations, missing.id)
	require.GreaterOrEqual(t, index, 0)
	missing.refuseShards.Store(false)
	missing.refuseEntries.Store(false)

	// The first of the write's other holders by ID makes the shard.
	others := c.except(missing)
	slices.SortFunc(others, func(a, b *haNode) int { return strings.Compare(a.id, b.id) })
	maker := others[0]
	_, err = maker.db.Exec(`UPDATE cluster_nodes SET health_status = ? WHERE id = ?`, cluster.HealthStatusHealthy, missing.id)
	require.NoError(t, err)
	startScrubber(t, maker.Server)
	maker.antiEntropyScrubber.CatchUp(missing.id, time.Unix(1, 0))
	require.Eventually(t, func() bool {
		_, err := missing.metadataStore.GetObject(ctx, "missed", "k")
		return err == nil && slices.Equal([]int{index}, missing.shardsHeld(t, "missed", "k", ""))
	}, 20*time.Second, 100*time.Millisecond)
}

// A node of another class that missed the entry of a write in shards is sent
// the entry alone: it holds no shard of it.
func TestANodeOutOfTheShardsOfAWriteIsSentItsEntryAlone(t *testing.T) {
	c := newHACluster(t, 5, 2)
	ctx := context.Background()
	c.keepClass(t, cluster.StorageClass{Name: "DEEP_ARCHIVE", Parity: true})
	for _, n := range c.nodes[2:] {
		c.putInClass(t, n, "DEEP_ARCHIVE")
	}
	require.NoError(t, c.nodes[0].bucketManager.CreateBucket(ctx, "", "deep", routingAdminID))
	missing := c.nodes[0]
	missing.refuseEntries.Store(true)
	putClassed(t, c.nodes[1], "deep", "k", "DEEP_ARCHIVE", payload(300<<10))
	_, err := missing.metadataStore.GetObject(ctx, "deep", "k")
	require.Error(t, err)
	missing.refuseEntries.Store(false)

	for _, n := range c.except(missing) {
		_, err := n.db.Exec(`UPDATE cluster_nodes SET health_status = ? WHERE id = ?`, cluster.HealthStatusHealthy, missing.id)
		require.NoError(t, err)
		startScrubber(t, n.Server)
		n.antiEntropyScrubber.CatchUp(missing.id, time.Unix(1, 0))
	}
	require.Eventually(t, func() bool {
		_, err := missing.metadataStore.GetObject(ctx, "deep", "k")
		return err == nil
	}, 20*time.Second, 100*time.Millisecond)
	assert.Empty(t, missing.shardsHeld(t, "deep", "k", ""))
	assert.Zero(t, missing.shards.Load())
}

// A node holding an earlier write of a key takes the entry of a later write
// cut in shards from a node that has it, in its own anti-entropy.
func TestANodeTakesTheEntryOfALaterWriteInShards(t *testing.T) {
	c := newParityCluster(t, 5, "later")
	ctx := context.Background()
	behind := c.nodes[3]
	_, err := c.nodes[0].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("later"), Key: aws.String("k"), Body: bytes.NewReader(payload(1000))})
	require.NoError(t, err)
	time.Sleep(1100 * time.Millisecond)
	behind.refuseShards.Store(true)
	behind.refuseEntries.Store(true)
	_, err = c.nodes[0].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("later"), Key: aws.String("k"), Body: bytes.NewReader(payload(2000))})
	require.NoError(t, err)
	want := c.nodes[0].entry(t, "later", "k").ETag
	require.NotEqual(t, want, behind.entry(t, "later", "k").ETag)
	behind.refuseShards.Store(false)
	behind.refuseEntries.Store(false)
	for _, n := range c.except(behind) {
		_, err := behind.db.Exec(`UPDATE cluster_nodes SET health_status = ? WHERE id = ?`, cluster.HealthStatusHealthy, n.id)
		require.NoError(t, err)
	}

	startScrubber(t, behind.Server)
	before := behind.scrubRuns(t)
	behind.antiEntropyScrubber.CatchUp(c.nodes[0].id, time.Unix(1, 0))
	require.Eventually(t, func() bool { return behind.scrubRuns(t) > before }, 20*time.Second, 100*time.Millisecond)
	assert.Equal(t, want, behind.entry(t, "later", "k").ETag)
}

// A write whose shards no longer fit on as many different nodes, once a node
// is removed, is cut again over the nodes left.
func TestARemovedNodeLeavesItsWritesCutAgain(t *testing.T) {
	c := newParityCluster(t, 4, "fewer")
	ctx := context.Background()
	data := payload(400000)
	_, err := c.nodes[0].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("fewer"), Key: aws.String("k"), Body: bytes.NewReader(data)})
	require.NoError(t, err)
	before := assertSharded(t, c, "fewer", "k", "", erasure.Layout{Data: 3, Parity: 1, Block: erasure.DefaultBlock})
	gone := c.byID(before[3])
	for _, n := range c.except(gone) {
		require.NoError(t, n.clusterManager.RemoveNode(ctx, gone.id))
	}
	rest := &haCluster{nodes: c.except(gone)}
	rest.repairAll(t)
	eventuallySharded(t, rest, "fewer", "k", erasure.Layout{Data: 2, Parity: 1, Block: erasure.DefaultBlock})
	rest.nodes[0].down.Store(true)
	assert.True(t, bytes.Equal(data, getBytes(t, rest.nodes[1].s3, "fewer", "k")))
}

func TestADeadNodesWriteIsCutOverTheOthersAndOverEveryNodeWhenItIsBack(t *testing.T) {
	c := newParityCluster(t, 4, "back")
	ctx := context.Background()
	data := payload(400000)
	_, err := c.nodes[0].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("back"), Key: aws.String("k"), Body: bytes.NewReader(data)})
	require.NoError(t, err)
	before := assertSharded(t, c, "back", "k", "", erasure.Layout{Data: 3, Parity: 1, Block: erasure.DefaultBlock})
	dead := c.byID(before[3])
	rest := &haCluster{nodes: c.except(dead)}
	setStatus := func(status string) {
		t.Helper()
		for _, n := range rest.nodes {
			_, err := n.db.Exec(`UPDATE cluster_nodes SET health_status = ? WHERE id = ?`, status, dead.id)
			require.NoError(t, err)
		}
	}
	everyNode := erasure.Layout{Data: 3, Parity: 1, Block: erasure.DefaultBlock}

	dead.down.Store(true)
	setStatus(cluster.HealthStatusDead)
	for _, n := range rest.nodes {
		require.NoError(t, n.deadNodeReconciler.RunOnce(ctx))
	}
	eventuallySharded(t, rest, "back", "k", erasure.Layout{Data: 2, Parity: 1, Block: erasure.DefaultBlock})
	assert.Equal(t, []int{3}, dead.shardsHeld(t, "back", "k", ""), "a dead node is told nothing")

	dead.down.Store(false)
	setStatus(cluster.HealthStatusHealthy)
	for _, n := range rest.nodes {
		startScrubber(t, n.Server)
		n.antiEntropyScrubber.CatchUp(dead.id, time.Unix(1, 0))
	}
	for _, n := range c.nodes {
		require.NoError(t, n.deadNodeReconciler.RunOnce(ctx))
	}
	after := eventuallySharded(t, c, "back", "k", everyNode)

	for _, n := range c.nodes {
		require.NoError(t, n.haSyncWorker.RepairPlacement(ctx))
	}
	assert.Equal(t, after, assertSharded(t, c, "back", "k", "", everyNode), "a repair with every node back moves nothing")
	for _, down := range after {
		c.byID(down).down.Store(true)
		reader := c.except(c.byID(down))[0]
		assert.True(t, bytes.Equal(data, getBytes(t, reader.s3, "back", "k")), "read on %s with %s down", reader.id, down)
		c.byID(down).down.Store(false)
	}
}

func TestASixthNodeWidensTheWrites(t *testing.T) {
	c := newParityCluster(t, 6, "wide")
	ctx := context.Background()
	sixth := c.nodes[5]
	setDrained := func(drained int) {
		for _, n := range c.except(sixth) {
			_, err := n.db.Exec(`UPDATE cluster_nodes SET drained = ? WHERE id = ?`, drained, sixth.id)
			require.NoError(t, err)
		}
	}
	setDrained(1)
	data := payload(600000)
	_, err := c.nodes[0].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("wide"), Key: aws.String("k"), Body: bytes.NewReader(data)})
	require.NoError(t, err)
	before := c.nodes[0].entry(t, "wide", "k")
	require.Equal(t, [2]int{3, 2}, [2]int{before.ECData, before.ECParity})

	setDrained(0)
	for _, n := range c.nodes {
		require.NoError(t, n.deadNodeReconciler.RunOnce(ctx))
	}
	locations := eventuallySharded(t, c, "wide", "k", erasure.Layout{Data: 4, Parity: 2, Block: erasure.DefaultBlock})
	for i, id := range before.Locations {
		assert.NotEqual(t, id, locations[i], "no node keeps the index it held: shard %d", i)
	}
	c.byID(locations[0]).down.Store(true)
	c.byID(locations[4]).down.Store(true)
	assert.True(t, bytes.Equal(data, getBytes(t, c.byID(locations[5]).s3, "wide", "k")))
}

func TestANodeBeyondTheShardsOfTheWritesIsGivenItsShare(t *testing.T) {
	const size = 32768
	c := newParityCluster(t, 11, "beyond")
	joined := c.nodes[10]
	c.setDrained(t, true, joined)
	keys := putMany(t, c.nodes[0], "beyond", 30, size)
	c.setDrained(t, false, joined)
	layout := erasure.Layout{Data: 8, Parity: 2, Block: erasure.DefaultBlock}
	shard := layout.ShardSize(size)
	held := make(map[string]int)
	for _, key := range keys {
		for _, id := range assertSharded(t, c, "beyond", key, "", layout) {
			held[id]++
		}
	}
	require.Zero(t, held[joined.id])
	room := make(map[*haNode]int64)
	for _, n := range c.nodes {
		room[n] = 60 * shard
	}
	c.setFreeOnEveryNode(t, freeOf(room, held, shard))

	c.repairEveryNode(t)
	held = make(map[string]int)
	var moved string
	for _, key := range keys {
		locations := eventuallySharded(t, c, "beyond", key, layout)
		for _, id := range locations {
			held[id]++
		}
		if slices.Contains(locations, joined.id) {
			moved = key
		}
	}
	assert.InDelta(t, 27, held[joined.id], 6)
	require.NotEmpty(t, moved)

	var down []*haNode
	for _, id := range c.nodes[0].entry(t, "beyond", moved).Locations {
		if id != joined.id && len(down) < 2 {
			down = append(down, c.byID(id))
		}
	}
	for _, n := range down {
		n.down.Store(true)
	}
	assert.True(t, bytes.Equal(payload(size), getBytes(t, joined.s3, "beyond", moved)))
}

// A write that cannot be cut in shards, a node refusing its shard, keeps its
// whole copies, and the shards the others took go.
func TestAWriteNotCutInShardsKeepsItsCopies(t *testing.T) {
	c := newHACluster(t, 3, 2)
	ctx := context.Background()
	require.NoError(t, c.nodes[0].bucketManager.CreateBucket(ctx, "", "keep", routingAdminID))
	data := payload(300000)
	_, err := c.nodes[0].s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("keep"), Key: aws.String("k"), Body: bytes.NewReader(data)})
	require.NoError(t, err)
	copies := c.nodes[0].entry(t, "keep", "k").Locations
	for _, n := range c.nodes {
		require.NoError(t, n.clusterManager.SetParity(ctx, true))
		n.refuseShards.Store(n.id != slices.Min(copies))
	}
	designated := c.byID(slices.Min(copies))
	before := 0
	for _, n := range c.except(designated) {
		before += int(n.shards.Load())
	}
	assert.Error(t, designated.haSyncWorker.RepairPlacement(ctx), "the repair reports the write it could not cut")
	for _, n := range c.nodes {
		e := n.entry(t, "keep", "k")
		assert.Zero(t, e.ECData)
		assert.Equal(t, copies, e.Locations)
		assert.Empty(t, n.shardsHeld(t, "keep", "k", ""), "no staged shard stays on %s", n.id)
	}
	for _, id := range copies {
		assert.True(t, c.byID(id).holds(t, "keep", "k", ""))
	}
}
