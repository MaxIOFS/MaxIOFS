package recovery

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A version restored from disk is the latest when it was written after the one
// the store has, as the store orders versions: by time, not by the text of the
// version IDs. Its sidecar keeps the time to the second, so within a second
// the IDs, this server's time to the nanosecond, decide.
func TestReconcileRestoresTheNewestVersionAsTheLatest(t *testing.T) {
	cases := []struct {
		name             string
		keptID           string
		keptAt           time.Time
		restoredID       string
		restoredAt       int64
		restoredIsLatest bool
	}{
		{"newer than the null version", metadata.NullVersionID, time.Unix(1765000000, 0),
			"1765000600000000000.bbbb", 1765000600, true},
		{"later in the same second", "1765000000500000000.aaaa", time.Unix(1765000000, 500000000),
			"1765000000900000000.bbbb", 1765000000, true},
		{"earlier in the same second", "1765000000500000000.aaaa", time.Unix(1765000000, 500000000),
			"1765000000100000000.bbbb", 1765000000, false},
		{"older than the latest", "1765000600000000000.aaaa", time.Unix(1765000600, 0),
			"1765000000000000000.bbbb", 1765000000, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dataDir, store, cleanup := setupReconcileTest(t)
			defer cleanup()
			ctx := context.Background()
			kept := &metadata.ObjectMetadata{Bucket: "bkt", Key: "doc.txt", VersionID: c.keptID,
				Size: 4, ETag: "kept", LastModified: c.keptAt, IsLatest: true}
			require.NoError(t, store.PutObjectVersion(ctx, kept, &metadata.ObjectVersion{VersionID: c.keptID,
				IsLatest: true, Key: "doc.txt", Size: 4, ETag: "kept", LastModified: c.keptAt}))
			writeObjectPairWithIdentity(t, dataDir, "b1/77/"+c.restoredID, "bkt", "doc.txt", c.restoredID, "restored", c.restoredAt)

			report, err := Reconcile(ctx, dataDir, store, logrus.StandardLogger())
			require.NoError(t, err)
			require.Equal(t, 1, report.VersionsRestored, "failures: %v", report.Failures)
			assert.True(t, report.Changed())

			current, err := store.GetObject(ctx, "bkt", "doc.txt")
			require.NoError(t, err)
			want := c.keptID
			if c.restoredIsLatest {
				want = c.restoredID
			}
			assert.Equal(t, want, current.VersionID)

			// The bucket's counts take in the restored version.
			bucket, err := store.GetBucket(ctx, "", "bkt")
			require.NoError(t, err)
			assert.Equal(t, int64(1), bucket.ObjectCount)
			assert.Equal(t, int64(len("kept")+len("restored")), bucket.TotalSize)
		})
	}
}

// In the layout where file names are digests, a file without the identity its
// sidecar keeps cannot be indexed: a failure, unless a write is still under
// way, its staging sidecar beside it.
func TestReconcileReportsAHashedFileWithoutIdentity(t *testing.T) {
	dataDir, store, cleanup := setupReconcileTest(t)
	defer cleanup()
	objectsRoot := filepath.Join(dataDir, "objects")
	require.NoError(t, storage.WriteLayoutVersion(objectsRoot, 2))
	dir := filepath.Join(objectsRoot, "bkt", "b1", "77")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "aa0912"), []byte("lost"), 0o640))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bb0913"), []byte("writing"), 0o640))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bb0913.metadata-staging"), []byte("{}"), 0o640))

	report, err := Reconcile(context.Background(), dataDir, store, logrus.StandardLogger())
	require.NoError(t, err)
	require.Len(t, report.Failures, 1, "failures: %v", report.Failures)
	assert.Contains(t, report.Failures[0], "aa0912: missing sidecar identity")
	assert.False(t, report.Changed())
}

// The sidecar of an encrypted object is compared by its original size; a
// stored size that is negative does not read.
func TestASidecarIsComparedByThePlainSize(t *testing.T) {
	entry := &metadata.ObjectMetadata{Key: "k", Size: 4, ETag: "e"}
	ok, err := sidecarComparable(entry, "", map[string]string{"encrypted": "true", "size": "32", "original-size": "4"})
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = sidecarComparable(entry, "", map[string]string{"encrypted": "true", "size": "32"})
	require.NoError(t, err)
	assert.False(t, ok, "no plain size to compare")
	ok, err = sidecarComparable(entry, "", map[string]string{"size": "-1"})
	require.Error(t, err)
	assert.False(t, ok)
}
