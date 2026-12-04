package metadata

import (
	"context"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An entry needs its bucket and its key, each of them.
func TestAnEntryNeedsItsBucketAndItsKey(t *testing.T) {
	store, cleanup := setupVersioningTestStore(t)
	defer cleanup()
	for _, obj := range []*ObjectMetadata{{Bucket: "b"}, {Key: "k"}} {
		assert.ErrorIs(t, store.PutObject(context.Background(), obj), ErrInvalidKey, "%+v", obj)
	}
}

func versionIDs(t *testing.T, store *PebbleStore) []string {
	t.Helper()
	versions, err := store.GetObjectVersions(context.Background(), "b", "k")
	require.NoError(t, err)
	var ids []string
	for _, v := range versions {
		ids = append(ids, v.VersionID)
	}
	return ids
}

// A version written over a null object keeps it as the null version.
func TestAVersionOverANullObjectKeepsIt(t *testing.T) {
	store, cleanup := setupVersioningTestStore(t)
	defer cleanup()
	ctx := context.Background()
	require.NoError(t, store.PutObject(ctx, &ObjectMetadata{Bucket: "b", Key: "k", Size: 1, ETag: "null-etag"}))
	require.NoError(t, store.PutObject(ctx, &ObjectMetadata{Bucket: "b", Key: "k", VersionID: "v1", IsLatest: true, Size: 2, ETag: "v1-etag"}))

	null, err := store.GetObject(ctx, "b", "k", NullVersionID)
	require.NoError(t, err)
	assert.Equal(t, "null-etag", null.ETag)
	assert.ElementsMatch(t, []string{"v1", NullVersionID}, versionIDs(t, store))
}

// A current entry that cannot be read is replaced, not kept as a version.
func TestAnUnreadableCurrentEntryIsReplaced(t *testing.T) {
	store, cleanup := setupVersioningTestStore(t)
	defer cleanup()
	ctx := context.Background()
	require.NoError(t, store.db.Set(objectKey("b", "k"), []byte("{"), pebble.Sync))

	require.NoError(t, store.PutObject(ctx, &ObjectMetadata{Bucket: "b", Key: "k", VersionID: "v1", IsLatest: true, Size: 2, ETag: "v1-etag"}))

	assert.Equal(t, []string{"v1"}, versionIDs(t, store))
	current, err := store.GetObject(ctx, "b", "k")
	require.NoError(t, err)
	assert.Equal(t, "v1", current.VersionID)
}

// A listing of every version stops at the number it is asked for, one too.
func TestAListingOfEveryVersionStopsAtItsSize(t *testing.T) {
	store := writeOneSecond(t)
	for _, maxKeys := range []int{1, 3} {
		versions, err := store.ListAllObjectVersions(context.Background(), "b", "", maxKeys)
		require.NoError(t, err)
		assert.Len(t, versions, maxKeys)
	}
}
