package recovery

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A bucket is a directory with a marker, at the top of the objects directory
// or in a tenant's directory. The previous layout kept a bucket's tenant and
// creation time in the marker's sidecar. Directories whose name starts with a
// dot and files are not buckets.
func TestDiscoverBucketsFindsGlobalAndTenantBuckets(t *testing.T) {
	root := t.TempDir()
	bucket := func(rel string) {
		require.NoError(t, os.MkdirAll(filepath.Join(root, rel), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(root, rel, ".maxiofs-bucket"), nil, 0o640))
	}
	bucket("global")
	bucket("tenant-a/photos")
	bucket("tenant-a/.hidden")
	bucket(".maxiofs/uploads")
	bucket("legacy")
	require.NoError(t, os.WriteFile(filepath.Join(root, "legacy", ".maxiofs-bucket.metadata"),
		[]byte(`{"tenant-id":"tenant-b","bucket-created":"2025-01-02T03:04:05Z"}`), 0o640))
	require.NoError(t, os.WriteFile(filepath.Join(root, "stray.txt"), nil, 0o640))
	require.NoError(t, os.WriteFile(filepath.Join(root, "tenant-a", "stray.txt"), nil, 0o640))

	buckets, err := discoverBuckets(root)
	require.NoError(t, err)
	found := map[string]*bucketEntry{}
	for _, b := range buckets {
		found[b.bucketPath] = b
	}
	require.Len(t, found, 3, "found %v", found)

	assert.Equal(t, "", found["global"].tenantID)
	assert.Equal(t, "photos", found["tenant-a/photos"].name)
	assert.Equal(t, "tenant-a", found["tenant-a/photos"].tenantID)
	require.Contains(t, found, "tenant-b/legacy")
	assert.Equal(t, "tenant-b", found["tenant-b/legacy"].tenantID)
	assert.True(t, found["tenant-b/legacy"].createdAt.Equal(time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)))

	_, err = discoverBuckets(filepath.Join(root, "missing"))
	require.ErrorContains(t, err, "failed to read objects directory")
}
