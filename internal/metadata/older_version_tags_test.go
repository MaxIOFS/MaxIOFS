package metadata

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func searchByTag(t *testing.T, store *PebbleStore, tag, value string) []string {
	t.Helper()
	found, _, err := store.SearchObjects(context.Background(), "b", "", "", 100, &ObjectFilter{Tags: map[string]string{tag: value}})
	require.NoError(t, err)
	var keys []string
	for _, obj := range found {
		keys = append(keys, obj.Key)
	}
	return keys
}

// An older version written after the current one, as a replica that arrives
// late writes it, leaves the key found by the tags of the current one.
func TestAnOlderVersionLeavesTheTagsOfTheCurrentOne(t *testing.T) {
	store, cleanup := setupVersioningTestStore(t)
	defer cleanup()
	ctx := context.Background()
	require.NoError(t, store.CreateBucket(ctx, &BucketMetadata{Name: "b", TenantID: "t", Versioning: &VersioningMetadata{Status: "Enabled"}}))

	require.NoError(t, store.PutObject(ctx, &ObjectMetadata{Bucket: "b", Key: "k", VersionID: "v2", IsLatest: true, Size: 1, ETag: "e", Tags: map[string]string{"state": "current"}}))
	require.NoError(t, store.PutObject(ctx, &ObjectMetadata{Bucket: "b", Key: "k", VersionID: "v1", Size: 1, ETag: "e", Tags: map[string]string{"state": "older"}}))

	current, err := store.GetObject(ctx, "b", "k")
	require.NoError(t, err)
	assert.Equal(t, "v2", current.VersionID)
	assert.Equal(t, []string{"k"}, searchByTag(t, store, "state", "current"))
	assert.Empty(t, searchByTag(t, store, "state", "older"))

	// A write that becomes current takes the place of the tags.
	require.NoError(t, store.PutObject(ctx, &ObjectMetadata{Bucket: "b", Key: "k", VersionID: "v3", IsLatest: true, Size: 1, ETag: "e", Tags: map[string]string{"state": "newest"}}))
	assert.Equal(t, []string{"k"}, searchByTag(t, store, "state", "newest"))
	assert.Empty(t, searchByTag(t, store, "state", "current"))
}
