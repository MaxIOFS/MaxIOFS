package metadata

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A scan reads so many entries a page at most, matching or not, the marker it
// starts at too, and gives the last it read as the next marker: the next page
// goes on after it.
func TestAScanStopsAtItsLimitAndGoesOn(t *testing.T) {
	store, cleanup := setupVersioningTestStore(t)
	defer cleanup()
	for _, key := range []string{"a", "b", "c", "d", "e"} {
		require.NoError(t, store.PutObject(context.Background(), &ObjectMetadata{Bucket: "b", Key: key, Size: 1, ETag: "e"}))
	}
	onlyE := func(obj *ObjectMetadata) bool { return obj.Key == "e" }

	var pages [][]string
	var markers []string
	marker := ""
	for range 5 {
		found, next, err := store.scanPage("b", "", marker, 10, 2, onlyE)
		require.NoError(t, err)
		var keys []string
		for _, obj := range found {
			keys = append(keys, obj.Key)
		}
		pages, markers = append(pages, keys), append(markers, next)
		if next == "" {
			break
		}
		marker = next
	}
	assert.Equal(t, [][]string{nil, nil, nil, {"e"}}, pages)
	assert.Equal(t, []string{"b", "c", "d", ""}, markers)
}
