package metadata

import (
	"context"
	"testing"
	"time"

	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sweepsLogged(hook *logtest.Hook) []any {
	var counts []any
	for _, entry := range hook.AllEntries() {
		if entry.Message == "Cleaned up stale multipart uploads" {
			counts = append(counts, entry.Data["count"])
		}
	}
	return counts
}

// The hourly sweep aborts the uploads started more than seven days ago, with
// their parts, and keeps the others. It logs how many it aborted, when any.
func TestTheSweepAbortsUploadsOlderThanAWeek(t *testing.T) {
	logger, hook := logtest.NewNullLogger()
	store, err := NewPebbleStore(PebbleOptions{DataDir: t.TempDir(), Logger: logger})
	require.NoError(t, err)
	defer store.Close()
	ctx := context.Background()
	now := time.Now()
	for id, started := range map[string]time.Time{
		"old":    now.Add(-7*24*time.Hour - time.Minute),
		"recent": now.Add(-7*24*time.Hour + time.Hour),
	} {
		require.NoError(t, store.CreateMultipartUpload(ctx, &MultipartUploadMetadata{UploadID: id, Bucket: "b", Key: "k", Initiated: started}))
		require.NoError(t, store.PutPart(ctx, &PartMetadata{UploadID: id, PartNumber: 1, Size: 1, ETag: "e"}))
	}

	store.cleanupStaleMultipartUploads()
	assert.Equal(t, []any{1}, sweepsLogged(hook))
	store.cleanupStaleMultipartUploads()
	assert.Equal(t, []any{1}, sweepsLogged(hook), "a sweep that aborts none says nothing")

	_, err = store.GetMultipartUpload(ctx, "old")
	assert.ErrorIs(t, err, ErrUploadNotFound)
	parts, err := store.ListParts(ctx, "old")
	require.NoError(t, err)
	assert.Empty(t, parts)

	_, err = store.GetMultipartUpload(ctx, "recent")
	assert.NoError(t, err)
	uploads, err := store.ListMultipartUploads(ctx, "b", "", 0)
	require.NoError(t, err)
	require.Len(t, uploads, 1)
	assert.Equal(t, "recent", uploads[0].UploadID)
}
