package recovery

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pointerStore is a metadata store in a directory of its own, written with
// raw entries as a crash can leave them, and read back after a repair.
type pointerStore struct {
	t   *testing.T
	dir string
}

func newPointerStore(t *testing.T) *pointerStore {
	return &pointerStore{t: t, dir: t.TempDir()}
}

func (p *pointerStore) open() *metadata.PebbleStore {
	store, err := metadata.NewPebbleStore(metadata.PebbleOptions{DataDir: p.dir, Logger: logrus.StandardLogger()})
	require.NoError(p.t, err)
	return store
}

// version is a version entry of bucket b, written minutes ago: of ten bytes,
// of none when it is empty, and without an ETag when it is a delete marker.
type version struct {
	key, id     string
	minutesAgo  int
	latest      bool
	empty       bool
	deleteMaker bool
}

// write stores raw entries: versions, and pointers named by key.
func (p *pointerStore) write(versions []version, pointers map[string]string, raw map[string]string) {
	store := p.open()
	defer store.Close() //nolint:errcheck
	ctx := context.Background()
	for _, v := range versions {
		meta := metadata.ObjectMetadata{Bucket: "b", Key: v.key, VersionID: v.id, IsLatest: v.latest,
			LastModified: time.Now().Add(-time.Duration(v.minutesAgo) * time.Minute)}
		if !v.deleteMaker {
			meta.Size, meta.ETag = 10, "etag-"+v.id
		}
		if v.empty {
			meta.Size = 0
		}
		data, err := json.Marshal(&meta)
		require.NoError(p.t, err)
		require.NoError(p.t, store.PutRaw(ctx, "version:b:"+v.key+":"+v.id, data))
	}
	for key, id := range pointers {
		data, err := json.Marshal(&metadata.ObjectMetadata{Bucket: "b", Key: key, VersionID: id, IsLatest: true, Size: 10, ETag: "etag-" + id})
		require.NoError(p.t, err)
		require.NoError(p.t, store.PutRaw(ctx, "obj:b:"+key, data))
	}
	for k, v := range raw {
		require.NoError(p.t, store.PutRaw(ctx, k, []byte(v)))
	}
}

// pointer is the version the pointer of key names, "" when there is none.
func (p *pointerStore) pointer(key string) string {
	store := p.open()
	defer store.Close() //nolint:errcheck
	data, err := store.GetRaw(context.Background(), "obj:b:"+key)
	if err == metadata.ErrNotFound {
		return ""
	}
	require.NoError(p.t, err)
	var meta metadata.ObjectMetadata
	require.NoError(p.t, json.Unmarshal(data, &meta))
	assert.True(p.t, meta.IsLatest)
	assert.Equal(p.t, key, meta.Key)
	return meta.VersionID
}

func (p *pointerStore) has(rawKey string) bool {
	store := p.open()
	defer store.Close() //nolint:errcheck
	_, err := store.GetRaw(context.Background(), rawKey)
	return err == nil
}

func (p *pointerStore) repair(dryRun, dropOrphans bool) *RepairReport {
	report, err := RepairLatestPointers(p.dir, dryRun, dropOrphans, nil)
	require.NoError(p.t, err)
	return report
}

// A missing pointer is rebuilt from the version flagged latest, an empty
// object's too; one there is left as it is; a key whose latest version is a
// delete marker gets none.
func TestRepairRebuildsAMissingPointerFromTheLatestVersion(t *testing.T) {
	p := newPointerStore(t)
	p.write([]version{
		{key: "lost", id: "1700000000000000000.aaaa", minutesAgo: 30},
		{key: "lost", id: "1700000000000000001.bbbb", minutesAgo: 20, latest: true},
		{key: "kept", id: "1700000000000000000.cccc", minutesAgo: 30, latest: true},
		{key: "deleted", id: "1700000000000000000.dddd", minutesAgo: 30},
		{key: "deleted", id: "1700000000000000001.eeee", minutesAgo: 20, latest: true, deleteMaker: true},
		{key: "empty", id: "1700000000000000000.ffff", minutesAgo: 20, latest: true, empty: true},
		{key: "flagged", id: "1700000000000000000.gggg", minutesAgo: 30, latest: true},
		{key: "flagged", id: "1700000000000000001.hhhh", minutesAgo: 10},
	}, map[string]string{"kept": "1700000000000000000.cccc"}, nil)

	report := p.repair(false, false)
	assert.Equal(t, 8, report.VersionKeysScanned)
	assert.Equal(t, 5, report.DistinctObjects)
	assert.Equal(t, 1, report.PointersPresent)
	assert.Equal(t, 3, report.PointersRebuilt)
	assert.Equal(t, 1, report.DeleteMarkerLatest)
	assert.Empty(t, report.Failures)
	assert.Equal(t, "1700000000000000001.bbbb", p.pointer("lost"))
	assert.Equal(t, "1700000000000000000.cccc", p.pointer("kept"))
	assert.Empty(t, p.pointer("deleted"))
	assert.Equal(t, "1700000000000000000.ffff", p.pointer("empty"))
	assert.Equal(t, "1700000000000000000.gggg", p.pointer("flagged"), "the flag decides, not the time")
}

// A dry run reports what it would rebuild and writes nothing.
func TestRepairDryRunWritesNothing(t *testing.T) {
	p := newPointerStore(t)
	p.write([]version{{key: "lost", id: "1700000000000000000.aaaa", latest: true}},
		nil, map[string]string{"version:nobucket": "{}"})

	report := p.repair(true, true)
	assert.Equal(t, 1, report.PointersRebuilt)
	assert.Equal(t, []string{"version:nobucket"}, report.Orphans)
	assert.Zero(t, report.OrphansDropped)
	assert.Empty(t, p.pointer("lost"))
	assert.True(t, p.has("version:nobucket"), "the orphan is still there")
}

// Entries that do not name a bucket, a key and a version are reported, and
// removed only when asked; an entry that does not read is a failure of its key
// alone. Neither stops the scan.
func TestRepairReportsOrphansAndUnreadableEntries(t *testing.T) {
	orphans := []string{
		"version::k:1700000000000000000.aaaa",
		"version:a-orphan",
		"version:b::1700000000000000000.aaaa",
		"version:b:k:",
		"version:b:onlyone",
	}
	raw := map[string]string{"version:b:broken:1700000000000000000.ffff": "not json"}
	for _, o := range orphans {
		raw[o] = "{}"
	}
	p := newPointerStore(t)
	p.write([]version{{key: "fine", id: "1700000000000000000.aaaa", latest: true}}, nil, raw)

	report := p.repair(false, false)
	assert.Equal(t, orphans, report.Orphans)
	assert.Zero(t, report.OrphansDropped)
	require.Len(t, report.Failures, 1)
	assert.Contains(t, report.Failures[0], "b/broken@1700000000000000000.ffff: bad version JSON")
	assert.Equal(t, "1700000000000000000.aaaa", p.pointer("fine"))
	assert.True(t, p.has("version:a-orphan"))

	report = p.repair(false, true)
	assert.Equal(t, len(orphans), report.OrphansDropped)
	for _, o := range orphans {
		assert.False(t, p.has(o), "%s is removed when asked", o)
	}
}

// The versions of a key are one object even when a key that extends it with a
// colon sorts among them: the pointer is rebuilt from the key's latest
// version, not from those before the other key's entries.
func TestRepairTakesAllTheVersionsOfAKeyWhoseEntriesAreInterleaved(t *testing.T) {
	p := newPointerStore(t)
	p.write([]version{
		{key: "report", id: "1700000000000000000.aaaa", minutesAgo: 30},
		{key: "report", id: "1800000000000000000.bbbb", minutesAgo: 10, latest: true},
		{key: "report:1765000000", id: "1700000000000000000.cccc", minutesAgo: 20, latest: true},
	}, nil, nil)

	report := p.repair(false, false)
	assert.Equal(t, 2, report.DistinctObjects)
	assert.Equal(t, 2, report.PointersRebuilt)
	assert.Equal(t, "1800000000000000000.bbbb", p.pointer("report"))
	assert.Equal(t, "1700000000000000000.cccc", p.pointer("report:1765000000"))
}

// When no version, or more than one, is flagged latest, as a crash halfway
// through a write can leave them, the latest is the newest, as the store orders
// versions: not the null version, nor the greatest of version IDs that are not
// times, as a replicated version keeps.
func TestRepairTakesTheNewestVersionWhenTheFlagsDoNotSay(t *testing.T) {
	p := newPointerStore(t)
	p.write([]version{
		{key: "was-null", id: metadata.NullVersionID, minutesAgo: 30},
		{key: "was-null", id: "1765000000000000000.aaaa", minutesAgo: 10},
		{key: "replicated", id: "zzzz-older", minutesAgo: 30, latest: true},
		{key: "replicated", id: "aaaa-newer", minutesAgo: 10, latest: true},
		{key: "unflagged", id: "1700000000000000000.aaaa", minutesAgo: 30},
		{key: "unflagged", id: "1800000000000000000.bbbb", minutesAgo: 10},
	}, nil, nil)

	p.repair(false, false)
	assert.Equal(t, "1800000000000000000.bbbb", p.pointer("unflagged"))
	assert.Equal(t, "1765000000000000000.aaaa", p.pointer("was-null"))
	assert.Equal(t, "aaaa-newer", p.pointer("replicated"))
}
