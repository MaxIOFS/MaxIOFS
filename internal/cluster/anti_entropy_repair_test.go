package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scrubPeer is a peer that answers the checksum batch with its entries and
// every other request with status and body, and keeps what it was sent.
type scrubPeer struct {
	mu        sync.Mutex
	entries   []ChecksumEntry
	status    int
	body      string
	unlisting bool
	sent      []string
}

func newScrubPeer(t *testing.T, status int) (*scrubPeer, *httptest.Server) {
	t.Helper()
	p := &scrubPeer{status: status}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ChecksumRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		_, _ = io.Copy(io.Discard, r.Body)
		endpoint := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/api/internal/cluster/ha/"), "/", 2)[0]
		p.mu.Lock()
		defer p.mu.Unlock()
		if endpoint == "checksum-batch" {
			// A node of an earlier release does not list versions.
			_ = json.NewEncoder(w).Encode(ChecksumResponse{Versions: req.Versions && !p.unlisting, Entries: p.entries})
			return
		}
		p.sent = append(p.sent, r.Method+" "+endpoint)
		w.WriteHeader(p.status)
		_, _ = io.WriteString(w, p.body)
	}))
	t.Cleanup(srv.Close)
	return p, srv
}

func (p *scrubPeer) received() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.sent...)
}

// scrubCase is a key k held here and a peer that answers status to what it is
// sent.
type scrubCase struct {
	ctx      context.Context
	node     *localNode
	peer     *scrubPeer
	peerID   string
	scrubber *AntiEntropyScrubber
	nodes    []*Node
	objects  []object.Object
	ids      []string
}

func newScrubCase(t *testing.T, versioned bool, status int, keys ...string) *scrubCase {
	t.Helper()
	ctx := context.Background()
	node := newLocalNode(t)
	b := &metadata.BucketMetadata{Name: "u"}
	if versioned {
		b.Versioning = &metadata.VersioningMetadata{Status: "Enabled"}
	}
	require.NoError(t, node.store.CreateBucket(ctx, b))
	if len(keys) == 0 {
		keys = []string{"k"}
	}
	for _, k := range keys {
		_, err := node.objects.PutObject(ctx, "u", k, strings.NewReader("data"), http.Header{})
		require.NoError(t, err)
	}
	ids, err := KeyVersionIDs(ctx, node.objects, "u", keys[0])
	require.NoError(t, err)
	peer, srv := newScrubPeer(t, status)
	mgr, _, nodes := newClusterWithPeers(t, 2, srv)
	listed, err := node.objects.ListObjects(ctx, "u", "", "", "", 10)
	require.NoError(t, err)
	return &scrubCase{ctx: ctx, node: node, peer: peer, peerID: nodes[0].ID, nodes: nodes, ids: ids,
		scrubber: NewAntiEntropyScrubber(node.objects, node.buckets, mgr, newFakeRawKV()), objects: listed.Objects}
}

// held is the peer's entry of the key as this node holds it, data included.
func (c *scrubCase) held() ChecksumEntry {
	o := c.objects[0]
	return ChecksumEntry{Key: o.Key, Found: true, ETag: o.ETag, Size: o.Size, LastModified: o.LastModified.Unix(),
		Versions: c.ids, Held: c.ids, HoldsCurrent: true}
}

func (c *scrubCase) scrub(ctx context.Context, delay time.Duration, entries ...ChecksumEntry) *ScrubCheckpoint {
	c.peer.entries = entries
	cp := &ScrubCheckpoint{}
	c.scrubber.processBatch(ctx, NewProxyClient(nil), c.nodes, "local", "u", c.objects, cp, delay)
	return cp
}

// A peer that holds the entry of an object without a version and lacks the
// data it is to hold is sent the data; a peer that refuses it leaves the key
// for the next round.
func TestTheScrubSendsThePeerTheDataItLacks(t *testing.T) {
	for status, fixed := range map[int]bool{http.StatusOK: true, http.StatusInternalServerError: false} {
		c := newScrubCase(t, false, status)
		require.Empty(t, c.objects[0].VersionID)
		c.objects[0].Locations = []string{"local", c.peerID}
		entry := c.held()
		entry.HoldsCurrent = false

		cp := c.scrub(c.ctx, 0, entry)
		assert.EqualValues(t, 1, cp.DivergencesFound, status)
		assert.Equal(t, fixed, cp.DivergencesFixed == 1, status)
		assert.Equal(t, !fixed, cp.Unreconciled == 1, status)
		assert.Contains(t, c.peer.received(), "PUT objects", status)
	}
}

// A peer that holds an object without a version with older locations is sent
// the entry alone.
func TestTheScrubSendsThePeerNewerLocations(t *testing.T) {
	for status, fixed := range map[int]bool{http.StatusOK: true, http.StatusInternalServerError: false} {
		c := newScrubCase(t, false, status)
		c.objects[0].Locations = []string{"local", c.peerID}
		c.objects[0].LocationsGen = 5
		entry := c.held()
		entry.LocationsGen = 2

		cp := c.scrub(c.ctx, 0, entry)
		assert.EqualValues(t, 1, cp.DivergencesFound, status)
		assert.Equal(t, fixed, cp.DivergencesFixed == 1, status)
		assert.Equal(t, []string{"PUT object-entry"}, c.peer.received(), status)
	}
}

// The same object, held alike, is no divergence and nothing is sent. A key
// with versions is held alike when its versions are: what the peer says of a
// current object without a version is not about it.
func TestTheScrubLeavesAKeyHeldAlike(t *testing.T) {
	for _, versioned := range []bool{false, true} {
		c := newScrubCase(t, versioned, http.StatusOK)
		c.objects[0].Locations = []string{"local", c.peerID}
		entry := c.held()
		entry.HoldsCurrent = !versioned
		cp := c.scrub(c.ctx, 0, entry)
		assert.EqualValues(t, 1, cp.ObjectsCompared, versioned)
		assert.Zero(t, cp.DivergencesFound, versioned)
		assert.Empty(t, c.peer.received(), versioned)
	}
}

// An object without a version cut in shards, pushed to a peer that lacks it,
// is sent with its shard made for the peer; a node that keeps no shards
// cannot, and leaves the key for the next round.
func TestTheScrubMakesTheShardOfAPushedObject(t *testing.T) {
	c := newScrubCase(t, false, http.StatusOK)
	c.objects[0].Locations = []string{"local", c.peerID}
	c.objects[0].ECData, c.objects[0].ECParity = 1, 1

	cp := c.scrub(c.ctx, 0, ChecksumEntry{Key: "k"})
	assert.EqualValues(t, 1, cp.DivergencesFound)
	assert.EqualValues(t, 1, cp.Unreconciled)
	assert.NotEmpty(t, c.peer.received())
}

// A key a peer lacks is sent once: an object without a version, or a
// versioned key with its versions, its current one among them.
func TestTheScrubSendsAMissingKeyOnce(t *testing.T) {
	for _, versioned := range []bool{false, true} {
		c := newScrubCase(t, versioned, http.StatusOK)
		require.Equal(t, versioned, c.objects[0].VersionID != "")
		c.objects[0].Locations = []string{"local", c.peerID}

		cp := c.scrub(c.ctx, 0, ChecksumEntry{Key: "k"})
		assert.EqualValues(t, 1, cp.DivergencesFixed, versioned)
		assert.Equal(t, []string{"PUT objects"}, c.peer.received(), versioned)
	}
}

// A key sent to a peer whose versions cannot be listed here is left for the
// next round.
func TestTheScrubLeavesAKeyWhoseVersionsCannotBeListed(t *testing.T) {
	c := newScrubCase(t, false, http.StatusOK)
	c.scrubber = NewAntiEntropyScrubber(unlistedVersions{c.node.objects}, c.node.buckets, c.scrubber.mgr, newFakeRawKV())

	cp := c.scrub(c.ctx, 0, ChecksumEntry{Key: "k"})
	assert.EqualValues(t, 1, cp.Unreconciled)
	assert.Equal(t, []string{"PUT objects"}, c.peer.received())
}

// An object cut in shards that a node of an earlier release, which lists no
// versions, holds alike is left alone.
func TestTheScrubLeavesAShardedObjectHeldAlikeByAnEarlierNode(t *testing.T) {
	c := newScrubCase(t, false, http.StatusOK)
	c.peer.unlisting = true
	c.objects[0].Locations = []string{"local", c.peerID}
	c.objects[0].ECData, c.objects[0].ECParity = 1, 1

	cp := c.scrub(c.ctx, 0, c.held())
	assert.Zero(t, cp.DivergencesFound)
	assert.Empty(t, c.peer.received())
}

// A key whose deletion cannot be told is left for the next round: neither
// sent nor removed.
func TestTheScrubLeavesAKeyWhoseDeletionCannotBeTold(t *testing.T) {
	c := newScrubCase(t, false, http.StatusOK)
	require.NoError(t, c.scrubber.mgr.db.Close())

	cp := c.scrub(c.ctx, 0, ChecksumEntry{Key: "k"})
	assert.EqualValues(t, 1, cp.ObjectsCompared)
	assert.EqualValues(t, 1, cp.Unreconciled)
	assert.Zero(t, cp.DivergencesFound)
	assert.Empty(t, c.peer.received())
}

// newer is the peer's entry of the key with other data written later.
func (c *scrubCase) newer() ChecksumEntry {
	o := c.objects[0]
	return ChecksumEntry{Key: o.Key, Found: true, ETag: `"other"`, Size: 5, LastModified: o.LastModified.Unix() + 100}
}

// data is what this node holds of key k.
func (c *scrubCase) data(t *testing.T) string {
	t.Helper()
	_, body, err := c.node.objects.GetObject(c.ctx, "u", "k")
	require.NoError(t, err)
	defer body.Close()
	b, err := io.ReadAll(body)
	require.NoError(t, err)
	return string(b)
}

// A key a peer holds written later is taken from it; one the peer fails to
// give is left for the next round, as it was here.
func TestTheScrubTakesANewerCopyFromThePeer(t *testing.T) {
	for status, fixed := range map[int]bool{http.StatusOK: true, http.StatusInternalServerError: false} {
		c := newScrubCase(t, false, status)
		c.peer.body = "newer"

		cp := c.scrub(c.ctx, 0, c.newer())
		assert.EqualValues(t, 1, cp.DivergencesFound, status)
		assert.Equal(t, fixed, cp.DivergencesFixed == 1, status)
		assert.Equal(t, !fixed, cp.Unreconciled == 1, status)
		assert.Equal(t, []string{"GET objects"}, c.peer.received(), status)
		want := map[bool]string{true: "newer", false: "data"}[fixed]
		assert.Equal(t, want, c.data(t), status)
	}
}

// A newer copy whose data is not to be held here is taken as its entry alone.
func TestTheScrubTakesTheEntryAloneOfANewerCopyHeldElsewhere(t *testing.T) {
	c := newScrubCase(t, false, http.StatusInternalServerError)
	entry := c.newer()
	entry.Locations = []string{c.peerID}

	cp := c.scrub(c.ctx, 0, entry)
	assert.EqualValues(t, 1, cp.Unreconciled)
	assert.Equal(t, []string{"GET object-entry"}, c.peer.received())
	assert.Equal(t, "data", c.data(t))
}

// undeletable is an object manager that deletes nothing.
type undeletable struct {
	object.Manager
}

func (undeletable) DeleteObject(context.Context, string, string, bool, ...string) (string, error) {
	return "", fmt.Errorf("read-only")
}

// A copy the cluster deleted after it was written, which the peer no longer
// holds, is removed here and not sent back; one that cannot be removed is left
// for the next round.
func TestTheScrubRemovesACopyTheClusterDeleted(t *testing.T) {
	for _, removable := range []bool{true, false} {
		c := newScrubCase(t, false, http.StatusOK)
		if !removable {
			c.scrubber = NewAntiEntropyScrubber(undeletable{c.node.objects}, c.node.buckets, c.scrubber.mgr, newFakeRawKV())
		}
		deletedAt := c.objects[0].LastModified.Unix() + 60
		require.NoError(t, RecordDeletion(c.ctx, c.scrubber.mgr.db, EntityTypeObject, ObjectTombstoneID("u", "k"), "other", deletedAt))

		cp := c.scrub(c.ctx, 0, ChecksumEntry{Key: "k"})
		assert.EqualValues(t, 1, cp.DivergencesFound, removable)
		assert.Equal(t, removable, cp.DivergencesFixed == 1, removable)
		assert.Equal(t, !removable, cp.Unreconciled == 1, removable)
		assert.Empty(t, c.peer.received(), removable)
		_, err := c.node.objects.GetObjectMetadata(c.ctx, "u", "k")
		assert.Equal(t, removable, errors.Is(err, object.ErrObjectNotFound), removable)
	}
}

// A scrub compares every key, and one stopped compares no more: stopped
// before it starts, none; stopped while it waits between keys, those before.
func TestAStoppedScrubComparesNoMore(t *testing.T) {
	c := newScrubCase(t, false, http.StatusOK, "a", "b")
	assert.EqualValues(t, 2, c.scrub(c.ctx, 0).ObjectsCompared, "not stopped")
	stopped, cancel := context.WithCancel(c.ctx)
	cancel()
	assert.Zero(t, c.scrub(stopped, 0).ObjectsCompared)

	stopping, cancel := context.WithCancel(c.ctx)
	time.AfterFunc(200*time.Millisecond, cancel)
	assert.EqualValues(t, 1, c.scrub(stopping, time.Hour).ObjectsCompared)
}
