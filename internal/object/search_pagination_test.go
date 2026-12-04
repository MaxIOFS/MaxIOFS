package object

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// searchEverything follows a search page by page, as the console does, and
// returns every object and common prefix it was given.
func searchEverything(t *testing.T, om *objectManager, bucket, delimiter string, maxKeys int) []string {
	t.Helper()
	var seen []string
	marker := ""
	for range 200 {
		r, err := om.SearchObjects(context.Background(), bucket, "", delimiter, marker, maxKeys, nil)
		require.NoError(t, err)
		require.LessOrEqual(t, len(r.Objects)+len(r.CommonPrefixes), maxKeys, "a page holds at most maxKeys")
		for _, o := range r.Objects {
			seen = append(seen, o.Key)
		}
		for _, p := range r.CommonPrefixes {
			seen = append(seen, p.Prefix)
		}
		if !r.IsTruncated {
			sort.Strings(seen)
			return seen
		}
		require.NotEmpty(t, r.NextMarker)
		marker = r.NextMarker
	}
	t.Fatal("the search does not end")
	return nil
}

func searchBucket(t *testing.T, keys ...string) (*objectManager, metadata.Store, string) {
	t.Helper()
	om, store, cleanup := setupTestManagerWithStore(t)
	t.Cleanup(cleanup)
	const bucket = "search-pages"
	ctx := context.Background()
	require.NoError(t, store.CreateBucket(ctx, &metadata.BucketMetadata{Name: bucket, OwnerID: "user-1"}))
	// Written side by side, the writes share their syncs of the store.
	errs := make([]error, len(keys))
	var wg sync.WaitGroup
	next := make(chan int)
	for range 32 {
		wg.Go(func() {
			for i := range next {
				errs[i] = store.PutObject(ctx, &metadata.ObjectMetadata{Bucket: bucket, Key: keys[i],
					Size: 1, ETag: "etag", LastModified: time.Now()})
			}
		})
	}
	for i := range keys {
		next <- i
	}
	close(next)
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	return om, store, bucket
}

// Page after page, a search gives each object and each common prefix once:
// none twice, none left out, whatever the size of the page. Keys that sort
// between a prefix and the next letter, b0.txt after b/, are no exception.
func TestSearchGivesEveryEntryOnceAcrossPages(t *testing.T) {
	keys := []string{"a.txt", "b/1", "b/2", "b0.txt", "ba.txt", "c/1", "d.txt", "e/1", "e/2", "f.txt"}
	om, _, bucket := searchBucket(t, keys...)

	folded := []string{"a.txt", "b/", "b0.txt", "ba.txt", "c/", "d.txt", "e/", "f.txt"}
	for _, maxKeys := range []int{1, 2, 3, 5, 100} {
		assert.Equal(t, folded, searchEverything(t, om, bucket, "/", maxKeys), "delimiter, %d a page", maxKeys)
	}
	assert.Equal(t, keys, searchEverything(t, om, bucket, "", 3), "no delimiter")
}

// A search reads at most 10000 entries a page. When they all fall under one
// prefix, the next page starts after it, not after the next letter.
func TestSearchGoesOnAfterAPrefixItCouldNotReadToTheEnd(t *testing.T) {
	keys := make([]string, 0, 10003)
	for i := range 10001 {
		keys = append(keys, fmt.Sprintf("big/%05d", i))
	}
	keys = append(keys, "big0.txt", "c.txt")
	om, _, bucket := searchBucket(t, keys...)

	assert.Equal(t, []string{"big/", "big0.txt", "c.txt"}, searchEverything(t, om, bucket, "/", 1000))

	// A page of more than 1000 reads ten times its size: one of 1001 reads them all.
	r, err := om.SearchObjects(context.Background(), bucket, "", "/", "", 1001, nil)
	require.NoError(t, err)
	assert.False(t, r.IsTruncated)
	assert.Len(t, r.Objects, 2)
}

// A search shows neither the files MaxIOFS keeps for itself nor the keys whose
// latest version is a delete marker. An empty object, with its ETag, it shows.
func TestSearchHidesInternalFilesAndDeleteMarkers(t *testing.T) {
	om, store, bucket := searchBucket(t, "a.txt")
	ctx := context.Background()
	for _, entry := range []*metadata.ObjectMetadata{
		{Key: ".maxiofs-bucket", Size: 5, ETag: "x"},
		{Key: "dir/.maxiofs-lock", Size: 5, ETag: "x"},
		{Key: "deleted", Size: 0, ETag: ""},
		{Key: "empty", Size: 0, ETag: "d41d8cd98f00b204e9800998ecf8427e"},
	} {
		entry.Bucket, entry.LastModified = bucket, time.Now()
		require.NoError(t, store.PutObject(ctx, entry))
	}

	assert.Equal(t, []string{"a.txt", "empty"}, searchEverything(t, om, bucket, "", 100))
	assert.Equal(t, []string{"a.txt", "empty"}, searchEverything(t, om, bucket, "/", 100))
}

// A page asked for without a size holds up to 1000 entries, as S3's.
func TestSearchPagesHoldAThousandWhenNoSizeIsAsked(t *testing.T) {
	om, _, bucket := searchBucket(t, "a", "b", "c")
	r, err := om.SearchObjects(context.Background(), bucket, "", "", "", 0, nil)
	require.NoError(t, err)
	assert.Equal(t, 1000, r.MaxKeys)
	assert.Len(t, r.Objects, 3)
	assert.False(t, r.IsTruncated)
}

// A page with a delimiter reads past its size to fill it: keys that fold into
// one folder take one place, and the page holds as many entries as it can.
func TestSearchFillsAPageOfFolders(t *testing.T) {
	om, _, bucket := searchBucket(t, "a/1", "a/2", "a/3", "b/1", "b/2", "b/3", "c.txt")
	r, err := om.SearchObjects(context.Background(), bucket, "", "/", "", 2, nil)
	require.NoError(t, err)
	assert.Equal(t, []CommonPrefix{{Prefix: "a/"}, {Prefix: "b/"}}, r.CommonPrefixes)
	assert.True(t, r.IsTruncated)
}

// A prefix that does not end in the delimiter folds the keys that go on with
// it, as S3 does: "a" over "a/1" gives the folder "a/".
func TestSearchFoldsKeysRightAfterThePrefix(t *testing.T) {
	om, _, bucket := searchBucket(t, "a/1", "a/2", "ab.txt", "a//x")
	r, err := om.SearchObjects(context.Background(), bucket, "a", "/", "", 100, nil)
	require.NoError(t, err)
	assert.Equal(t, []CommonPrefix{{Prefix: "a/"}}, r.CommonPrefixes)
	require.Len(t, r.Objects, 1)
	assert.Equal(t, "ab.txt", r.Objects[0].Key)
}
