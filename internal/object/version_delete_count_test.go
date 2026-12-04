package object

import (
	"context"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tiedVersions puts in the store, oldest first, the versions of key: each the
// latest when written. A version without an ETag is a delete marker.
func tiedVersions(t *testing.T, store metadata.Store, bucket, key string, versions ...metadata.ObjectMetadata) {
	t.Helper()
	ctx := context.Background()
	for _, v := range versions {
		v.Bucket, v.Key = bucket, key
		if v.ETag != "" {
			v.Size = 5
		}
		require.NoError(t, store.PutObjectVersion(ctx, &v, &metadata.ObjectVersion{VersionID: v.VersionID, IsLatest: true}))
	}
	require.NoError(t, store.RecalculateBucketStats(ctx, "", bucket))
}

// Two versions of one second are ordered by when they were written, as the
// store promotes them: whatever order the IDs give the two, and whatever
// fraction of the second a delete marker keeps. Deleting the latest version
// counts the key as the store then shows it: still there when a version comes
// up, gone when a delete marker does.
func TestDeletingTheLatestVersionCountsTheKeyAsTheStoreShowsIt(t *testing.T) {
	second := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, tc := range []struct {
		name             string
		marker, real     metadata.ObjectMetadata
		visibleAfterward bool
	}{
		{"a version written after the marker comes up",
			metadata.ObjectMetadata{VersionID: "a-marker", WrittenAt: 1},
			metadata.ObjectMetadata{VersionID: "b-real", ETag: `"e"`, WrittenAt: 2}, true},
		{"a marker written after the version comes up",
			metadata.ObjectMetadata{VersionID: "b-marker", WrittenAt: 2},
			metadata.ObjectMetadata{VersionID: "a-real", ETag: `"e"`, WrittenAt: 1}, false},
		{"a version written after a marker later in the second comes up",
			metadata.ObjectMetadata{VersionID: "b-marker", WrittenAt: 1, LastModified: second.Add(300 * time.Millisecond)},
			metadata.ObjectMetadata{VersionID: "a-real", ETag: `"e"`, WrittenAt: 2}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			om, store := setupAccountingManager(t)
			const bucket, key = "acct-ties", "k"
			require.NoError(t, store.CreateBucket(ctx, &metadata.BucketMetadata{Name: bucket, OwnerID: "u"}))
			if tc.marker.LastModified.IsZero() {
				tc.marker.LastModified = second
			}
			tc.real.LastModified = second
			older, newer := tc.marker, tc.real
			if older.WrittenAt > newer.WrittenAt {
				older, newer = newer, older
			}
			tiedVersions(t, store, bucket, key, older, newer,
				metadata.ObjectMetadata{VersionID: "c-latest", ETag: `"e3"`, LastModified: second.Add(time.Second), WrittenAt: 3})

			_, err := om.DeleteObject(ctx, bucket, key, false, "c-latest")
			require.NoError(t, err)

			current, err := store.GetObject(ctx, bucket, key)
			require.NoError(t, err)
			assert.Equal(t, tc.visibleAfterward, !isMetadataDeleteMarker(current), "the store shows %s", current.VersionID)
			assertAccountingAgrees(t, om, store, bucket)
		})
	}
}
