package metadata

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeOneSecond writes, in one second, the versions a client makes there:
// two versions, a delete marker, then a version written after it. A version
// keeps the second of its Last-Modified; the marker, its fraction too.
func writeOneSecond(t *testing.T) *PebbleStore {
	t.Helper()
	store, cleanup := setupVersioningTestStore(t)
	t.Cleanup(cleanup)
	ctx := context.Background()
	require.NoError(t, store.CreateBucket(ctx, &BucketMetadata{Name: "b", TenantID: "t", Versioning: &VersioningMetadata{Status: "Enabled"}}))
	second := time.Unix(1_800_000_000, 0)
	for i, w := range []struct {
		id       string
		modified time.Time
	}{
		{"v1", second},
		{"v2", second},
		{"m3", second.Add(500 * time.Millisecond)},
		{"v4", second},
	} {
		obj := &ObjectMetadata{Bucket: "b", Key: "k", VersionID: w.id, LastModified: w.modified, WrittenAt: int64(i + 1), Size: 1, ETag: "e"}
		require.NoError(t, store.PutObjectVersion(ctx, obj, &ObjectVersion{VersionID: w.id, IsLatest: true, Key: "k", LastModified: w.modified}))
	}
	return store
}

func listedOrder(versions []*ObjectVersion) (ids []string, latest []string) {
	for _, v := range versions {
		ids = append(ids, v.VersionID)
		if v.IsLatest {
			latest = append(latest, v.VersionID)
		}
	}
	return ids, latest
}

// Every listing of the versions of a key orders them as the writes were
// ordered, newest first, and the first is the one the key serves.
func TestVersionListingsFollowTheOrderOfTheWrites(t *testing.T) {
	store := writeOneSecond(t)
	ctx := context.Background()
	want := []string{"v4", "m3", "v2", "v1"}

	current, err := store.GetObject(ctx, "b", "k")
	require.NoError(t, err)
	assert.Equal(t, "v4", current.VersionID)

	versions, err := store.GetObjectVersions(ctx, "b", "k")
	require.NoError(t, err)
	ids, latest := listedOrder(versions)
	assert.Equal(t, want, ids, "GetObjectVersions")
	assert.Equal(t, []string{"v4"}, latest, "GetObjectVersions")

	versions, err = store.ListAllObjectVersions(ctx, "b", "", 0)
	require.NoError(t, err)
	ids, latest = listedOrder(versions)
	assert.Equal(t, want, ids, "ListAllObjectVersions")
	assert.Equal(t, []string{"v4"}, latest, "ListAllObjectVersions")

	page, err := store.ListObjectVersionsPage(ctx, "b", "", "", "", "", 100)
	require.NoError(t, err)
	ids, latest = listedOrder(page.Versions)
	assert.Equal(t, want, ids, "ListObjectVersionsPage")
	assert.Equal(t, []string{"v4"}, latest, "ListObjectVersionsPage")
}
