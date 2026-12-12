package metadata

import (
	"context"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newVersionsStore(t *testing.T) (Store, context.Context) {
	t.Helper()
	store, cleanup := setupObjectTestStore(t)
	t.Cleanup(cleanup)
	ctx := context.Background()
	require.NoError(t, store.CreateBucket(ctx, &BucketMetadata{Name: "b", OwnerID: "o"}))
	return store, ctx
}

func putLatestVersion(t *testing.T, store Store, key, versionID string) {
	t.Helper()
	obj := &ObjectMetadata{Bucket: "b", Key: key, Size: 3, ETag: "e-" + versionID, LastModified: time.Now()}
	require.NoError(t, store.PutObjectVersion(context.Background(), obj, &ObjectVersion{VersionID: versionID, IsLatest: true, Key: key}))
}

// A new latest version of a key leaves the versions of a key it is a prefix
// of, "a" of "a:b", as they were.
func TestANewLatestVersionLeavesAnotherKeyAlone(t *testing.T) {
	store, ctx := newVersionsStore(t)
	putLatestVersion(t, store, "a:b", "v1")
	putLatestVersion(t, store, "a", "v2")
	other, err := store.GetObject(ctx, "b", "a:b", "v1")
	require.NoError(t, err)
	assert.True(t, other.IsLatest)
}

// Deleting the null version while it is the current entry makes the newest
// version left the current one.
func TestDeletingTheCurrentNullVersionPromotesTheNextOne(t *testing.T) {
	store, ctx := newVersionsStore(t)
	putLatestVersion(t, store, "k", "v1")
	require.NoError(t, store.PutObject(ctx, &ObjectMetadata{Bucket: "b", Key: "k", Size: 4, ETag: "null-etag", LastModified: time.Now()}))
	require.NoError(t, store.DeleteObjectVersion(ctx, "b", "k", NullVersionID))
	current, err := store.GetObject(ctx, "b", "k")
	require.NoError(t, err)
	assert.Equal(t, "v1", current.VersionID)
}

// A retention past its date holds nothing: the bucket has no compliance
// lock and counts no retained object; one still in force is counted.
func TestAnExpiredRetentionHoldsNothing(t *testing.T) {
	store, ctx := newVersionsStore(t)
	put := func(key, mode string, until time.Time) {
		require.NoError(t, store.PutObject(ctx, &ObjectMetadata{Bucket: "b", Key: key, Size: 1, ETag: "e", LastModified: time.Now(),
			Retention: &RetentionMetadata{Mode: mode, RetainUntilDate: until}}))
	}
	put("old-compliance", "COMPLIANCE", time.Now().Add(-time.Hour))
	put("old-governance", "GOVERNANCE", time.Now().Add(-time.Hour))
	locked, err := store.HasActiveComplianceRetention(ctx, "b")
	require.NoError(t, err)
	assert.False(t, locked)
	counts, err := store.(*PebbleStore).RecalculateBucketStatsCounting(ctx, "", "b")
	require.NoError(t, err)
	assert.Equal(t, RetentionCounts{}, counts)

	put("compliance", "COMPLIANCE", time.Now().Add(time.Hour))
	locked, err = store.HasActiveComplianceRetention(ctx, "b")
	require.NoError(t, err)
	assert.True(t, locked)
	counts, err = store.(*PebbleStore).RecalculateBucketStatsCounting(ctx, "", "b")
	require.NoError(t, err)
	assert.Equal(t, RetentionCounts{Compliance: 1}, counts)
}

// The usage of a bucket never goes below zero.
func TestABucketsUsageNeverGoesBelowZero(t *testing.T) {
	store, ctx := newVersionsStore(t)
	require.NoError(t, store.UpdateBucketMetrics(ctx, "", "b", 1, 10))
	require.NoError(t, store.UpdateBucketMetrics(ctx, "", "b", -5, -100))
	bucket, err := store.GetBucket(ctx, "", "b")
	require.NoError(t, err)
	assert.Equal(t, int64(0), bucket.ObjectCount)
	assert.Equal(t, int64(0), bucket.TotalSize)
}

// A main entry that does not read is not taken for the null version.
func TestAMainEntryThatDoesNotReadIsNotTheNullVersion(t *testing.T) {
	store, ctx := newVersionsStore(t)
	require.NoError(t, store.(*PebbleStore).db.Set(objectKey("b", "k"), []byte("{not json"), nil))
	err := store.DeleteObjectVersion(ctx, "b", "k", NullVersionID)
	require.ErrorIs(t, err, ErrVersionNotFound)
}

// Deleting the latest version makes the one before it found by its tags
// again, and no longer by the tags of the version deleted.
func TestThePromotedVersionIsFoundByItsTags(t *testing.T) {
	store, ctx := newVersionsStore(t)
	for _, v := range []struct{ id, tag string }{{"v1", "old"}, {"v2", "new"}} {
		obj := &ObjectMetadata{Bucket: "b", Key: "k", Size: 3, ETag: "e-" + v.id, LastModified: time.Now(), Tags: map[string]string{"t": v.tag}}
		require.NoError(t, store.PutObjectVersion(ctx, obj, &ObjectVersion{VersionID: v.id, IsLatest: true, Key: "k"}))
	}
	require.NoError(t, store.DeleteObjectVersion(ctx, "b", "k", "v2"))
	found, err := store.ListObjectsByTags(ctx, "b", map[string]string{"t": "old"})
	require.NoError(t, err)
	require.Len(t, found, 1)
	assert.Equal(t, "v1", found[0].VersionID)
	idx, err := store.(*PebbleStore).pebbleGet(tagIndexKey("b", "t", "new", "k"))
	assert.Nil(t, idx, "the deleted version's tags are out of the index")
	assert.ErrorIs(t, err, pebble.ErrNotFound)
}
